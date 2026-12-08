// Package service turns ISO 8583 messages into decisions: a dedupe row claims each message, policy and the ledger are
// called inside the deadline, and the answer and its event are stored together before the reply goes out.
package service

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	moov "github.com/moov-io/iso8583"
	gootel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

const tracerName = "services/card-auth"

// Row statuses.
const (
	statusInFlight    = "in_flight"
	statusDone        = "done"
	statusVoidPending = "void_pending"
	statusVoided      = "voided"
)

// Outcomes label drizzle_auth_duration_seconds.
const (
	outcomeApproved = "approved"
	outcomeDeclined = "declined"
	outcomeReversed = "reversed"
	outcomeVoid     = "void"
	outcomeReplayed = "replayed"
	outcomeNetwork  = "network"
	outcomeInvalid  = "invalid"
	outcomeNoReply  = "no_reply"
	outcomePanic    = "panic"
)

// Options configure a Handler.
type Options struct {
	// PANKey keys the card number HMAC, used as raw bytes.
	PANKey []byte
	// Deadline is the time a message has from receipt to its reply. PolicyBudget and LedgerBudget cap the policy call
	// and each ledger call inside it. VoidInterval is the tick of the void loop. MarkBudget bounds the void_pending mark.
	Deadline, PolicyBudget, LedgerBudget, VoidInterval, MarkBudget time.Duration
	// CardQueueDepth bounds how many taps of one card may wait in line, the one calling included (at least 1).
	CardQueueDepth int
}

// Handler answers 0100, 0400 and 0800 messages. It is safe for concurrent use and any number of replicas can share a
// database: the dedupe row is the only coordination.
type Handler struct {
	pool     *pgxpool.Pool
	markPool *pgxpool.Pool
	clock    clock.Clock
	policy   policyv1.PolicyServiceClient
	ledger   ledgerv1.LedgerServiceClient
	opts     Options
	metrics  *metrics
	cards    *cardQueue

	mu      sync.RWMutex
	closing bool
	wg      sync.WaitGroup
}

// New builds a Handler. Both pools must connect as card_auth_app. markPool serves only the void mark, so a burst that
// takes every connection of pool cannot keep a 91 from being recorded and sent.
func New(pool, markPool *pgxpool.Pool, clk clock.Clock, policy policyv1.PolicyServiceClient, ledger ledgerv1.LedgerServiceClient, opts Options) (*Handler, error) {
	if opts.CardQueueDepth < 1 {
		return nil, fmt.Errorf("card queue depth %d: want at least 1", opts.CardQueueDepth)
	}
	m, err := newMetrics(gootel.Meter(tracerName))
	if err != nil {
		return nil, err
	}
	return &Handler{pool: pool, markPool: markPool, clock: clk, policy: policy, ledger: ledger, opts: opts, metrics: m, cards: newCardQueue(opts.CardQueueDepth)}, nil
}

// Handle is the iso8583.Handler. A nil return sends no reply, which is what a message does when the service cannot
// say what became of it: the network's retry or the stale takeover resolves it.
func (h *Handler) Handle(req *moov.Message) (reply *moov.Message) {
	h.mu.RLock()
	if h.closing {
		h.mu.RUnlock()
		return nil
	}
	h.wg.Add(1)
	h.mu.RUnlock()
	defer h.wg.Done()

	start := h.clock.Now()
	mti, _ := req.GetMTI()
	ctx, span := gootel.Tracer(tracerName).Start(context.Background(), "card-auth "+mti, trace.WithAttributes(attribute.String("mti", mti)))
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, h.opts.Deadline)
	defer cancel()

	outcome := outcomeNoReply
	defer func() {
		if rec := recover(); rec != nil {
			// The panic value could be anything, so only its type is logged; the stack shows where.
			slog.ErrorContext(ctx, "card-auth: handler panic", "mti", mti, "panic_type", fmt.Sprintf("%T", rec), "stack", string(debug.Stack()))
			reply, outcome = nil, outcomePanic
		}
		code := "none"
		if reply != nil {
			code, _ = reply.GetString(39)
		}
		span.SetAttributes(attribute.String("response_code", code))
		h.metrics.request(ctx, mti, code)
		h.metrics.total(ctx, outcome, h.clock.Now().Sub(start))
	}()

	switch mti {
	case "0100":
		reply, outcome = h.authorize(ctx, req)
	case "0400":
		reply, outcome = h.reverse(ctx, req)
	case "0800":
		reply, outcome = h.network(req)
	default:
		// The server hands over requests only, so this is a programming error; there is no reply type to answer with.
		slog.WarnContext(ctx, "card-auth: unsupported message type, sending no reply", "mti", mti)
	}
	return reply
}

// Shutdown stops accepting messages and waits for the ones in flight, up to ctx's end. Call it before closing the
// server, so no handler loses its connection mid-way.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// network answers a sign-on (001) or echo (301) with 00 and touches no database.
func (h *Handler) network(msg *moov.Message) (*moov.Message, string) {
	if code, ok := field(msg, 70); !ok || (code != "001" && code != "301") {
		return formatError(msg)
	}
	return newReply(msg, codeApproved), outcomeNetwork
}

func formatError(msg *moov.Message) (*moov.Message, string) {
	return newReply(msg, codeFormatError), outcomeInvalid
}

func newReply(req *moov.Message, code string) *moov.Message {
	reply, err := iso8583.NewReply(req, code)
	if err != nil {
		slog.Error("card-auth: cannot build a reply", "err", err)
		return nil
	}
	return reply
}

// replyFromRow rebuilds the reply a stored row stands for: the code and approval code come from the row, everything
// else from the request now in hand. A row still in flight has no reply.
func replyFromRow(req *moov.Message, row db.AuthMessage) *moov.Message {
	var code string
	switch row.Status {
	case statusDone:
		code = deref(row.ResponseCode)
	case statusVoidPending, statusVoided:
		code = codeIssuerTimeout
	default:
		return nil
	}
	reply := newReply(req, code)
	if reply != nil && code == codeApproved && row.ApprovalCode != nil {
		if err := reply.Field(38, *row.ApprovalCode); err != nil {
			slog.Error("card-auth: cannot set the approval code", "err", err)
			return nil
		}
	}
	return reply
}

// replay answers a message whose dedupe key is already settled. The key is only DE32|DE11|DE7, so a STAN reused by
// another transaction must not get that transaction's stored reply.
func (h *Handler) replay(ctx context.Context, msg *moov.Message, r *request, row db.AuthMessage) (*moov.Message, string) {
	if row.LifecycleID != r.lifecycle || row.Kind != r.kind || (r.kind != kindReversal && row.AmountMinor != r.amount) {
		slog.WarnContext(ctx, "card-auth: dedupe key reused by a different transaction", "dedupe_key", r.key)
		return formatError(msg)
	}
	return replyFromRow(msg, row), outcomeReplayed
}

func outcomeOf(row db.AuthMessage) string {
	switch {
	case row.Status != statusDone:
		return outcomeVoid
	case row.Kind == kindReversal:
		return outcomeReversed
	case deref(row.ResponseCode) == codeApproved:
		return outcomeApproved
	}
	return outcomeDeclined
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func annotate(ctx context.Context, r *request) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("stan", r.stan), attribute.String("lifecycle_id", r.lifecycle))
}

func (h *Handler) observe(ctx context.Context, stage string, since time.Time) {
	h.metrics.stage(ctx, stage, h.clock.Now().Sub(since))
}

// rollback ends tx on its own short context: the handler's may already be spent, and a rollback that cannot be sent
// would leave the connection busy.
func rollback(ctx context.Context, tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
