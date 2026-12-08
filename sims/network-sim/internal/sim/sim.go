// Package sim plays the merchant and the card network: it builds 0100 and 0400 messages, sends them to the issuer over
// ISO 8583 and keeps what it sent, so a retransmission is the same message and a restart loses no sequence number.
// It knows nothing of Drizzle's internals; the issuer is only an ISO 8583 peer (ADR 0048).
package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

var (
	// ErrInvalid wraps every refusal of a bad request.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound is returned for a merchant or lifecycle the simulator does not know.
	ErrNotFound = errors.New("not found")
)

const (
	// reversalAttempts is how often a 0400 is sent when no 0410 comes back. A retry is the same message.
	reversalAttempts = 3
	// minReversalTimeout gives card-auth time to take over a stuck reversal: it answers a retry only once the
	// first attempt is older than its deadline plus a grace.
	minReversalTimeout = 300 * time.Millisecond
	maxAmount          = 999_999_999_999
)

// Issuer is the way to the issuer. *iso8583.Client satisfies it.
type Issuer interface {
	Send(ctx context.Context, req *moov.Message) (*moov.Message, error)
}

// Options are the simulator's settings.
type Options struct {
	// AcquirerID is DE32.
	AcquirerID string
	// ReplyTimeout is how long a 0100 waits for its 0110.
	ReplyTimeout time.Duration
	// RetryPause is how long a reversal waits before it is sent again after the connection to the issuer closed, so a
	// restarted issuer can be reached. Zero means one second.
	RetryPause time.Duration
	// Interchange is the starting value of the interchange switch: "rules" (the default), "flat" or "off".
	Interchange string
	// ChainID, SettlementAddress: where the settlement advice says to pay. The asset is USDC.
	ChainID           int64
	SettlementAddress string
}

// Faults are switches a test or a demo flips. They are process state: a restart clears them.
type Faults struct {
	// LoseReplies makes every 0100 behave as if its 0110 never arrived: the network counts a timeout and sends a
	// timeout reversal. The 0100 is still sent.
	LoseReplies bool `json:"lose_replies"`
	// BadControlTotal serves each clearing file with its trailer totals changed (the hash still matches the lines).
	BadControlTotal bool `json:"bad_control_total"`
	// BadChecksum serves each clearing file with a wrong sha256 in its trailer.
	BadChecksum bool `json:"bad_checksum"`
	// AdviceOffsetMinor is added to net_minor in the settlement advice as it is served, and changes nothing else: the stored
	// file, its trailer and the day's own net stay true.
	AdviceOffsetMinor int64 `json:"advice_offset_minor"`
	// SlowRepliesMS holds each 0110 this long after it arrived and was stored, before the caller gets it. The wait is not
	// part of the reply timeout, so it changes latency and never the outcome. 0 to MaxSlowRepliesMS.
	SlowRepliesMS int64 `json:"slow_replies_ms"`
	// DuplicateMessages sends every 0100 a second time, byte for byte, once its first reply is in. The caller gets the
	// first reply. No copy follows a 0100 that timed out.
	DuplicateMessages bool `json:"duplicate_messages"`
}

// MaxSlowRepliesMS keeps a slow reply well inside the five minutes after which a retry takes over the request's claim
// and would send a second 0100 on a new lifecycle.
const MaxSlowRepliesMS = 60_000

// Sim is the simulator. It is safe for concurrent use.
type Sim struct {
	pool   *pgxpool.Pool
	q      *db.Queries
	clock  clock.Clock
	issuer Issuer
	opts   Options
	faults atomic.Pointer[Faults]
	mode   atomic.Pointer[string]
}

// New builds a Sim over pool (the network_sim_app role) and an issuer.
func New(pool *pgxpool.Pool, clk clock.Clock, issuer Issuer, opts Options) (*Sim, error) {
	if opts.AcquirerID == "" || opts.ReplyTimeout <= 0 {
		return nil, errors.New("sim: AcquirerID and ReplyTimeout are required")
	}
	if opts.RetryPause <= 0 {
		opts.RetryPause = time.Second
	}
	s := &Sim{pool: pool, q: db.New(pool), clock: clk, issuer: issuer, opts: opts}
	s.faults.Store(&Faults{})
	if opts.Interchange == "" {
		opts.Interchange = "rules"
	}
	if err := s.SetInterchange(opts.Interchange); err != nil {
		return nil, fmt.Errorf("sim: Interchange: %w", err)
	}
	return s, nil
}

// Faults returns the current switches.
func (s *Sim) Faults() Faults { return *s.faults.Load() }

// SetFaults replaces the switches.
func (s *Sim) SetFaults(f Faults) { s.faults.Store(&f) }

func (s *Sim) losing() bool { return s.faults.Load().LoseReplies }

// AuthRequest asks for one authorization on a fresh lifecycle.
type AuthRequest struct {
	PAN         string `json:"pan"`
	Expiry      string `json:"expiry"`
	AmountMinor int64  `json:"amount_minor"`
	// Currency is USD, EUR or GBP, or a three-digit ISO 4217 number. Empty means USD.
	Currency   string `json:"currency"`
	MerchantID string `json:"merchant_id"`
	// AuthType is FIN or EST. Empty means FIN.
	AuthType string `json:"auth_type"`
	// Presence is the DE22 entry mode, set by the route that took the request and never by its body. Empty is a tap.
	Presence string `json:"-"`
}

// ReverseRequest asks for a reversal of one lifecycle.
type ReverseRequest struct {
	LifecycleID string `json:"lifecycle_id"`
	// NewTotalMinor makes a partial reversal: the total the lifecycle should hold afterwards. Nil reverses all.
	NewTotalMinor *int64 `json:"new_total_minor"`
}

// Outcome is what the issuer answered, or that it did not.
type Outcome struct {
	LifecycleID string `json:"lifecycle_id"`
	STAN        string `json:"stan"`
	// ResponseCode is DE39 of the reply; empty when no reply came.
	ResponseCode string `json:"response_code"`
	ApprovalCode string `json:"approval_code,omitempty"`
	// TimedOut means no reply came in time.
	TimedOut bool `json:"timed_out,omitempty"`
	// TimeoutReversalCode is the 0410 code of the reversal the network sent after a 0100 timed out.
	TimeoutReversalCode string `json:"timeout_reversal_code,omitempty"`
	// SendLatency is how long the 0100 waited for its reply; the load run reads it. It is not part of the API reply.
	SendLatency time.Duration `json:"-"`
}

var currencies = map[string]string{"USD": "840", "EUR": "978", "GBP": "826"}

func (r AuthRequest) validate() (currency, authType string, err error) {
	switch {
	case !digits(r.PAN, 13, 19):
		return "", "", fmt.Errorf("%w: pan must be 13 to 19 digits", ErrInvalid)
	case !digits(r.Expiry, 4, 4):
		return "", "", fmt.Errorf("%w: expiry must be YYMM", ErrInvalid)
	case r.AmountMinor < 0 || r.AmountMinor > maxAmount:
		return "", "", fmt.Errorf("%w: amount_minor must be 0 to %d", ErrInvalid, int64(maxAmount))
	case strings.TrimSpace(r.MerchantID) == "":
		return "", "", fmt.Errorf("%w: merchant_id is required", ErrInvalid)
	}
	currency = r.Currency
	if currency == "" {
		currency = "USD"
	}
	if n, ok := currencies[currency]; ok {
		currency = n
	} else if !digits(currency, 3, 3) {
		return "", "", fmt.Errorf("%w: currency must be USD, EUR, GBP or three digits", ErrInvalid)
	}
	authType = r.AuthType
	if authType == "" {
		authType = "FIN"
	}
	if authType != "FIN" && authType != "EST" {
		return "", "", fmt.Errorf("%w: auth_type must be FIN or EST", ErrInvalid)
	}
	return currency, authType, nil
}

func digits(s string, min, max int) bool {
	return len(s) >= min && len(s) <= max && strings.Trim(s, "0123456789") == ""
}

// Authorize assigns a lifecycle ID and a STAN, stores the message, sends it and records the answer. A reply that does
// not come within the timeout is a timeout: the network then sends a timeout reversal, as a real one does.
func (s *Sim) Authorize(ctx context.Context, in AuthRequest) (Outcome, error) {
	return s.authorize(ctx, in, false)
}

func (s *Sim) authorize(ctx context.Context, in AuthRequest, lose bool) (Outcome, error) {
	a, m, err := s.newAuthorization(ctx, in)
	if err != nil {
		return Outcome{}, err
	}
	return s.deliver(ctx, a, m, lose || s.losing())
}

func (s *Sim) newAuthorization(ctx context.Context, in AuthRequest) (db.Authorization, db.Merchant, error) {
	return s.insertAuthorization(ctx, s.q, in)
}

// insertAuthorization stores the 0100 to send on q, which may be a transaction.
func (s *Sim) insertAuthorization(ctx context.Context, q *db.Queries, in AuthRequest) (db.Authorization, db.Merchant, error) {
	currency, authType, err := in.validate()
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	m, err := merchantOn(ctx, q, in.MerchantID)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	lifecycle, err := q.NextLifecycleID(ctx)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	stan, err := q.NextSTAN(ctx)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	date, err := s.openDate(ctx, q)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	now := s.clock.Now()
	p := db.InsertAuthorizationParams{
		LifecycleID: fmt.Sprintf("%015d", lifecycle), Pan: in.PAN, Expiry: in.Expiry, MerchantID: m.MerchantID,
		AmountMinor: in.AmountMinor, Currency: currency, AuthType: authType, AcquirerID: s.opts.AcquirerID,
		Stan: fmt.Sprintf("%06d", stan), TransmittedAt: de7(now), BusinessDate: date, Presence: cmp.Or(in.Presence, entryModeTap), Now: now,
	}
	// The row is stored before the send, so a crash after it leaves a record of what may be in flight.
	if err := q.InsertAuthorization(ctx, p); err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	a, err := q.GetAuthorization(ctx, p.LifecycleID)
	return a, m, err
}

// deliver sends the stored 0100 once and records the reply. lose discards the reply as if it never arrived.
func (s *Sim) deliver(ctx context.Context, a db.Authorization, m db.Merchant, lose bool) (Outcome, error) {
	req, err := request(a, m)
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{LifecycleID: a.LifecycleID, STAN: a.Stan}
	faults := s.Faults()
	var reply *moov.Message
	if lose {
		// The send still goes out and its answer is ignored, so the reversal below races the 0100 as it would after a
		// real timeout. Either order must leave no hold.
		go func() { _, _ = s.send(context.WithoutCancel(ctx), req, s.opts.ReplyTimeout) }()
		err = iso8583.ErrTimeout
	} else {
		// The service clock's readings carry no monotonic time, so a wall-clock step mid-run would skew the gate's figure.
		sentAt := time.Now()
		reply, err = s.send(ctx, req, s.opts.ReplyTimeout)
		out.SendLatency = time.Since(sentAt)
	}
	if err != nil {
		// Whatever went wrong, the 0100 may have reached the issuer, so the call must end in a reply the API can store: a
		// retry then replays it instead of sending a second 0100 on a new lifecycle.
		if !errors.Is(err, iso8583.ErrTimeout) {
			slog.Warn("0100 not answered", "lifecycle_id", a.LifecycleID, "err", err)
		}
		return s.afterTimeout(ctx, a, m, out)
	}
	code, _ := reply.GetString(39)
	approval, _ := reply.GetString(38)
	out.ResponseCode, out.ApprovalCode = code, approval
	if faults.DuplicateMessages {
		s.sendCopy(ctx, req, a.LifecycleID, code, approval)
	}
	var approvalPtr *string
	if approval != "" {
		approvalPtr = &approval
	}
	if err := s.q.AnswerAuthorization(ctx, db.AnswerAuthorizationParams{
		ResponseCode: code, ApprovalCode: approvalPtr, Now: s.clock.Now(), LifecycleID: a.LifecycleID,
	}); err != nil {
		slog.Error("could not record the issuer's answer", "lifecycle_id", a.LifecycleID, "err", err)
	}
	if faults.SlowRepliesMS > 0 {
		select {
		case <-time.After(time.Duration(faults.SlowRepliesMS) * time.Millisecond):
		case <-ctx.Done():
		}
	}
	return out, nil
}

// sendCopy sends the answered 0100 again, as a network that duplicates a message would. Only after the first reply: two
// identical messages in flight on one connection would share a waiter. The first reply stands whatever the copy gets.
func (s *Sim) sendCopy(ctx context.Context, req *moov.Message, lifecycleID, code, approval string) {
	reply, err := s.send(ctx, req, s.opts.ReplyTimeout)
	if err != nil {
		slog.Warn("duplicate 0100 not answered", "lifecycle_id", lifecycleID, "err", err)
		return
	}
	again, _ := reply.GetString(39)
	againApproval, _ := reply.GetString(38)
	if again != code || againApproval != approval {
		slog.Error("duplicate 0100 answered differently", "lifecycle_id", lifecycleID, "first", code, "copy", again)
	}
}

// afterTimeout sends the timeout reversal. Its failures are logged, not returned: the 0100 has gone out, so the timeout
// is the outcome whatever else breaks.
func (s *Sim) afterTimeout(ctx context.Context, a db.Authorization, m db.Merchant, out Outcome) (Outcome, error) {
	out.TimedOut = true
	if err := s.q.TimeOutAuthorization(ctx, db.TimeOutAuthorizationParams{Now: s.clock.Now(), LifecycleID: a.LifecycleID}); err != nil {
		slog.Error("could not record the timeout", "lifecycle_id", a.LifecycleID, "err", err)
	}
	rev, err := s.reverse(ctx, a, m, nil, "timeout")
	if err != nil {
		slog.Error("timeout reversal failed", "lifecycle_id", a.LifecycleID, "err", err)
		return out, nil
	}
	out.TimeoutReversalCode = rev.ResponseCode
	return out, nil
}

// Reverse sends a 0400 for a lifecycle under a new STAN. Calling it again sends another reversal, as a merchant retrying
// would; it is not the same message resent.
func (s *Sim) Reverse(ctx context.Context, in ReverseRequest) (Outcome, error) {
	if !digits(in.LifecycleID, 15, 15) {
		return Outcome{}, fmt.Errorf("%w: lifecycle_id must be 15 digits", ErrInvalid)
	}
	if in.NewTotalMinor != nil && (*in.NewTotalMinor < 0 || *in.NewTotalMinor > maxAmount) {
		return Outcome{}, fmt.Errorf("%w: new_total_minor must be 0 to %d", ErrInvalid, int64(maxAmount))
	}
	a, err := s.q.GetAuthorization(ctx, in.LifecycleID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Outcome{}, fmt.Errorf("%w: lifecycle %s", ErrNotFound, in.LifecycleID)
	}
	if err != nil {
		return Outcome{}, err
	}
	m, err := s.merchant(ctx, a.MerchantID)
	if err != nil {
		return Outcome{}, err
	}
	return s.reverse(ctx, a, m, in.NewTotalMinor, "merchant")
}

func (s *Sim) reverse(ctx context.Context, a db.Authorization, m db.Merchant, newTotal *int64, reason string) (Outcome, error) {
	r, err := s.insertReversal(ctx, s.q, a.LifecycleID, newTotal, reason)
	if err != nil {
		return Outcome{}, err
	}
	return s.sendReversal(ctx, a, m, r)
}

// insertReversal stores a 0400 under a new STAN on q, which may be a transaction.
func (s *Sim) insertReversal(ctx context.Context, q *db.Queries, lifecycleID string, newTotal *int64, reason string) (db.Reversal, error) {
	stan, err := q.NextSTAN(ctx)
	if err != nil {
		return db.Reversal{}, err
	}
	now := s.clock.Now()
	r := db.Reversal{LifecycleID: lifecycleID, Stan: fmt.Sprintf("%06d", stan), TransmittedAt: de7(now), NewTotalMinor: newTotal, Reason: reason}
	return r, q.InsertReversal(ctx, db.InsertReversalParams{
		LifecycleID: r.LifecycleID, Stan: r.Stan, TransmittedAt: r.TransmittedAt, NewTotalMinor: newTotal, Reason: reason, Now: now,
	})
}

// sendReversal sends the stored 0400 and records the answer.
func (s *Sim) sendReversal(ctx context.Context, a db.Authorization, m db.Merchant, r db.Reversal) (Outcome, error) {
	req, err := reversalMessage(a, m, r)
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{LifecycleID: a.LifecycleID, STAN: r.Stan}
	timeout := max(s.opts.ReplyTimeout, minReversalTimeout)
	var reply *moov.Message
	for attempt := range reversalAttempts {
		if attempt > 0 && errors.Is(err, iso8583.ErrClosed) {
			select {
			case <-time.After(s.opts.RetryPause):
			case <-ctx.Done():
			}
		}
		// Sequential retries of one message: the client keeps one waiter per message identity. A closed connection is
		// retried like a timeout: the 0400 is idempotent at the issuer, and the redialled connection carries it.
		if reply, err = s.send(ctx, req, timeout); !errors.Is(err, iso8583.ErrTimeout) && !errors.Is(err, iso8583.ErrClosed) {
			break
		}
	}
	if errors.Is(err, iso8583.ErrTimeout) || errors.Is(err, iso8583.ErrClosed) {
		out.TimedOut = true
		slog.Warn("reversal unanswered", "lifecycle_id", a.LifecycleID, "stan", r.Stan, "attempts", reversalAttempts)
		return out, s.q.LeaveReversalUnanswered(ctx, db.LeaveReversalUnansweredParams{Now: s.clock.Now(), LifecycleID: r.LifecycleID, Stan: r.Stan})
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("send 0400: %w", err)
	}
	out.ResponseCode, _ = reply.GetString(39)
	return out, s.q.AnswerReversal(ctx, db.AnswerReversalParams{ResponseCode: out.ResponseCode, Now: s.clock.Now(), LifecycleID: r.LifecycleID, Stan: r.Stan})
}

func (s *Sim) send(ctx context.Context, req *moov.Message, timeout time.Duration) (*moov.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.issuer.Send(ctx, req)
}

func (s *Sim) merchant(ctx context.Context, id string) (db.Merchant, error) {
	return merchantOn(ctx, s.q, id)
}

func merchantOn(ctx context.Context, q *db.Queries, id string) (db.Merchant, error) {
	m, err := q.GetMerchant(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Merchant{}, fmt.Errorf("%w: merchant %q", ErrNotFound, id)
	}
	return m, err
}

// de7 is DE7, MMDDhhmmss in UTC.
func de7(t time.Time) string { return t.UTC().Format("0102150405") }
