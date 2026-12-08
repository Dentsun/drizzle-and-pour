package sim

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

var (
	// ErrTokenRejected means a payment token failed a check: no card message is sent.
	ErrTokenRejected = errors.New("token rejected")
	// ErrUnknownMerchant means the merchant of a token request is not one of the simulator's.
	ErrUnknownMerchant = errors.New("unknown merchant")
	// ErrInvalidCard means the card number fails the Luhn check, the one thing the simulator can tell about a card.
	ErrInvalidCard = errors.New("invalid card")
)

const (
	// MaxTokenLife is the longest a token may live (contract: expires_at at most five minutes ahead).
	MaxTokenLife = 5 * time.Minute
	minToken     = 32
	maxToken     = 128
	maxSession   = 128
)

var (
	cardNumber  = regexp.MustCompile(`^[0-9]{12,19}$`)
	cardExpiry  = regexp.MustCompile(`^[0-9]{2}(0[1-9]|1[0-2])$`)
	merchantID  = regexp.MustCompile(`^\S(.*\S)?$`)
	currencyISO = regexp.MustCompile(`^[A-Z]{3}$`)
)

// KeyHash is what the merchants table stores for an API key or a token. Both are random and long, so a plain SHA-256
// is enough and lets a request find its row by one indexed lookup.
func KeyHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// TokenCard is the card of a payment-token request. Logged or printed, it shows the last four digits only.
type TokenCard struct {
	Number string `json:"number"`
	Expiry string `json:"expiry"`
}

func (c TokenCard) String() string       { return "card ending " + pan.Last4(c.Number) }
func (c TokenCard) GoString() string     { return c.String() }
func (c TokenCard) LogValue() slog.Value { return slog.StringValue(c.String()) }

// TokenRequest is the body of POST /v1/acquirer/payment_tokens.
type TokenRequest struct {
	Card      TokenCard `json:"card"`
	Allowance struct {
		MerchantID        string    `json:"merchant_id"`
		CheckoutSessionID string    `json:"checkout_session_id"`
		MaxAmountMinor    int64     `json:"max_amount_minor"`
		Currency          string    `json:"currency"`
		ExpiresAt         time.Time `json:"expires_at"`
	} `json:"allowance"`
}

// LogValue keeps the card's own redaction under a JSON log handler, which would otherwise marshal its fields.
func (r TokenRequest) LogValue() slog.Value {
	return slog.GroupValue(slog.Any("card", r.Card), slog.String("merchant_id", r.Allowance.MerchantID))
}

// Validate checks the shape the contract fixes. A message never repeats the card number.
func (r TokenRequest) Validate(now time.Time) error {
	a := r.Allowance
	switch {
	case !cardNumber.MatchString(r.Card.Number):
		return fmt.Errorf("%w: card.number must be 12 to 19 digits", ErrInvalid)
	case !cardExpiry.MatchString(r.Card.Expiry):
		return fmt.Errorf("%w: card.expiry must be YYMM", ErrInvalid)
	case !ValidMerchantID(a.MerchantID):
		return fmt.Errorf("%w: allowance.merchant_id must be 1 to 15 characters with no leading or trailing space", ErrInvalid)
	case !validSession(a.CheckoutSessionID):
		return fmt.Errorf("%w: allowance.checkout_session_id must be 1 to %d characters", ErrInvalid, maxSession)
	case a.MaxAmountMinor < 1 || a.MaxAmountMinor > maxAmount:
		return fmt.Errorf("%w: allowance.max_amount_minor must be 1 to %d", ErrInvalid, int64(maxAmount))
	case !validCurrency(a.Currency):
		return fmt.Errorf("%w: allowance.currency must be USD, EUR or GBP", ErrInvalid)
	case !a.ExpiresAt.After(now) || a.ExpiresAt.After(now.Add(MaxTokenLife)):
		return fmt.Errorf("%w: allowance.expires_at must be in the future and at most five minutes ahead", ErrInvalid)
	}
	return nil
}

// ValidMerchantID reports whether s is a merchant ID: 1 to 15 characters with no leading or trailing space.
func ValidMerchantID(s string) bool { return len(s) >= 1 && len(s) <= 15 && merchantID.MatchString(s) }
func validSession(s string) bool    { return len(s) >= 1 && len(s) <= maxSession }
func validCurrency(s string) bool   { _, ok := currencies[s]; return ok && currencyISO.MatchString(s) }

// CreatePaymentToken stores a new one-time token bound to the request's bounds and returns it. The token is the only
// copy: the table keeps its hash.
func (s *Sim) CreatePaymentToken(ctx context.Context, in TokenRequest) (string, error) {
	if err := in.Validate(s.clock.Now()); err != nil {
		return "", err
	}
	if _, err := s.merchant(ctx, in.Allowance.MerchantID); errors.Is(err, ErrNotFound) {
		return "", fmt.Errorf("%w: allowance.merchant_id is not a known merchant", ErrUnknownMerchant)
	} else if err != nil {
		return "", err
	}
	if !luhn(in.Card.Number) {
		return "", fmt.Errorf("%w: card.number fails the check digit", ErrInvalidCard)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "pt_" + base64.RawURLEncoding.EncodeToString(raw)
	a := in.Allowance
	err := s.q.InsertPaymentToken(ctx, db.InsertPaymentTokenParams{
		TokenHash: KeyHash(token), Pan: in.Card.Number, Expiry: in.Card.Expiry, MerchantID: a.MerchantID, CheckoutSessionID: a.CheckoutSessionID,
		MaxAmountMinor: a.MaxAmountMinor, Currency: a.Currency, ExpiresAt: a.ExpiresAt, Now: s.clock.Now(),
	})
	return token, err
}

// luhn reports whether the digits pass the Luhn check.
func luhn(digits string) bool {
	sum := 0
	for i := range len(digits) {
		d := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

// TokenAuthRequest is the body of POST /v1/acquirer/authorizations.
type TokenAuthRequest struct {
	Token             string `json:"token"`
	MerchantID        string `json:"merchant_id"`
	CheckoutSessionID string `json:"checkout_session_id"`
	AmountMinor       int64  `json:"amount_minor"`
	Currency          string `json:"currency"`
}

// Validate checks the shape the contract fixes.
func (r TokenAuthRequest) Validate() error {
	switch {
	case len(r.Token) < minToken || len(r.Token) > maxToken:
		return fmt.Errorf("%w: token must be %d to %d characters", ErrInvalid, minToken, maxToken)
	case !ValidMerchantID(r.MerchantID):
		return fmt.Errorf("%w: merchant_id must be 1 to 15 characters with no leading or trailing space", ErrInvalid)
	case !validSession(r.CheckoutSessionID):
		return fmt.Errorf("%w: checkout_session_id must be 1 to %d characters", ErrInvalid, maxSession)
	case r.AmountMinor < 1 || r.AmountMinor > maxAmount:
		return fmt.Errorf("%w: amount_minor must be 1 to %d", ErrInvalid, int64(maxAmount))
	case !validCurrency(r.Currency):
		return fmt.Errorf("%w: currency must be USD, EUR or GBP", ErrInvalid)
	}
	return nil
}

// AuthorizeToken spends the token and stores the authorization with its packed 0100 in one transaction, then sends
// it. key names the caller's call (its idempotency scope and key). A token that fails a check is refused with
// ErrTokenRejected before any card message, unless this same call spent it: that is a retry after a crash, and it
// answers the authorization the spend made (ADR 0118). Once the transaction commits the call always ends in an
// Outcome (a timeout when no answer is in hand), so the API can store a reply.
func (s *Sim) AuthorizeToken(ctx context.Context, in TokenAuthRequest, key string) (Outcome, error) {
	a, m, err := s.spendAndStore(ctx, in, key)
	if errors.Is(err, ErrTokenRejected) {
		prior, lookupErr := s.q.GetTokenAuthorization(ctx, db.GetTokenAuthorizationParams{TokenHash: KeyHash(in.Token), CallHash: callHash(in, key)})
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			return Outcome{}, err
		}
		if lookupErr != nil {
			return Outcome{}, lookupErr
		}
		return s.resume(ctx, prior)
	}
	if err != nil {
		return Outcome{}, err
	}
	return s.deliver(ctx, a, m, s.losing())
}

// callHash identifies one acquirer call: its key and every field of its body but the token, which the row holds as
// token_hash. Only a retry of that same call may resume the authorization its spend made.
func callHash(in TokenAuthRequest, key string) []byte {
	return KeyHash(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", key, in.MerchantID, in.CheckoutSessionID, in.AmountMinor, in.Currency))
}

// resume answers a token authorization whose call ended before its reply was stored. A recorded answer or timeout is
// answered from the row: after a timeout the reversal has gone out, so nothing is sent again. An unanswered one resends
// its stored 0100, which card-auth dedupes by STAN (INV-5).
func (s *Sim) resume(ctx context.Context, a db.Authorization) (Outcome, error) {
	out := Outcome{LifecycleID: a.LifecycleID, STAN: a.Stan}
	switch a.Status {
	case "answered":
		if a.ResponseCode != nil {
			out.ResponseCode = *a.ResponseCode
		}
		if a.ApprovalCode != nil {
			out.ApprovalCode = *a.ApprovalCode
		}
		return out, nil
	case "timed_out":
		out.TimedOut = true
		return out, nil
	}
	m, err := s.merchant(ctx, a.MerchantID)
	if err != nil {
		return Outcome{}, err
	}
	return s.deliver(ctx, a, m, s.losing())
}

func (s *Sim) spendAndStore(ctx context.Context, in TokenAuthRequest, key string) (db.Authorization, db.Merchant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	now := s.clock.Now()
	spent, err := q.SpendPaymentToken(ctx, db.SpendPaymentTokenParams{
		TokenHash: KeyHash(in.Token), Now: &now, MerchantID: in.MerchantID, CheckoutSessionID: in.CheckoutSessionID,
		Currency: in.Currency, AmountMinor: in.AmountMinor,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// whyRejected reads through the pool, so this transaction's connection goes back first: with every connection
		// held by a spend that waits for one, that read would never return.
		_ = tx.Rollback(ctx)
		return db.Authorization{}, db.Merchant{}, s.whyRejected(ctx, in, now)
	}
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	a, m, err := s.insertAuthorization(ctx, q, AuthRequest{
		PAN: spent.Pan, Expiry: spent.Expiry, AmountMinor: in.AmountMinor, Currency: in.Currency, MerchantID: in.MerchantID, AuthType: "FIN",
		Presence: entryModeOnline,
	})
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	// Built and packed before the commit, so a 0100 that cannot be built leaves the token unspent.
	msg, err := authMessage(a, m)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	a.Request, err = iso8583.Pack(msg)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	a.TokenHash, a.CallHash = KeyHash(in.Token), callHash(in, key)
	if err := q.StoreTokenRequest(ctx, db.StoreTokenRequestParams{
		Request: a.Request, TokenHash: a.TokenHash, CallHash: a.CallHash, LifecycleID: a.LifecycleID,
	}); err != nil {
		return db.Authorization{}, db.Merchant{}, err
	}
	return a, m, tx.Commit(ctx)
}

// whyRejected names the failed check for the message. It reads after the failed update, so a token another request
// spent in between reads as already used.
func (s *Sim) whyRejected(ctx context.Context, in TokenAuthRequest, now time.Time) error {
	reject := func(why string) error { return fmt.Errorf("%w: %s", ErrTokenRejected, why) }
	t, err := s.q.GetPaymentToken(ctx, KeyHash(in.Token))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return reject("the token is not known")
	case err != nil:
		return err
	case t.UsedAt != nil:
		return reject("the token has already been used")
	case !t.ExpiresAt.After(now):
		return reject("the token has expired")
	case t.MerchantID != in.MerchantID:
		return reject("the token is not for this merchant")
	case t.CheckoutSessionID != in.CheckoutSessionID:
		return reject("the token is for another checkout session")
	case t.Currency != in.Currency:
		return reject("the currency is not the token's")
	}
	return reject("amount_minor is above the token's maximum")
}

// ReverseForMerchant sends a 0400 for a lifecycle that belongs to the merchant. Another merchant's lifecycle is no
// different from an unknown one.
func (s *Sim) ReverseForMerchant(ctx context.Context, merchant, lifecycleID string) (Outcome, error) {
	if !digits(lifecycleID, 15, 15) {
		return Outcome{}, fmt.Errorf("%w: lifecycle_id must be 15 digits", ErrInvalid)
	}
	a, err := s.q.GetAuthorization(ctx, lifecycleID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && a.MerchantID != merchant) {
		return Outcome{}, fmt.Errorf("%w: no such authorization", ErrNotFound)
	}
	if err != nil {
		return Outcome{}, err
	}
	m, err := s.merchant(ctx, merchant)
	if err != nil {
		return Outcome{}, err
	}
	// The check and the reversal's row share the business-date lock queue() takes, so a capture and a reversal commit one
	// after the other and the second sees the first: approved() counts a reversal still on the wire. The 0400 goes out
	// after the commit, so no send holds the lock.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if _, err := q.LockBusinessDate(ctx); err != nil {
		return Outcome{}, err
	}
	if t, err := q.LifecycleTotals(ctx, lifecycleID); err != nil {
		return Outcome{}, err
	} else if t.CapturedMinor > 0 {
		return Outcome{}, fmt.Errorf("%w: the authorization has been captured, refund it instead", ErrInvalidState)
	}
	r, err := s.insertReversal(ctx, q, lifecycleID, nil, "merchant")
	if err != nil {
		return Outcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Outcome{}, err
	}
	return s.sendReversal(ctx, a, m, r)
}

// MerchantForKey returns the merchant whose API key this is, or ErrNotFound.
func (s *Sim) MerchantForKey(ctx context.Context, key string) (string, error) {
	m, err := s.q.FindMerchantByKeyHash(ctx, KeyHash(key))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return m.MerchantID, err
}

// SetMerchantKeys makes keys (merchant ID to API key) the only valid merchant keys, in one transaction. An unknown
// merchant is an error.
func SetMerchantKeys(ctx context.Context, pool *pgxpool.Pool, keys map[string]string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	if err := q.ClearMerchantKeys(ctx); err != nil {
		return err
	}
	for id, key := range keys {
		n, err := q.SetMerchantKey(ctx, db.SetMerchantKeyParams{KeyHash: KeyHash(key), MerchantID: id})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("merchant keys: %q is not a known merchant", strings.TrimSpace(id))
		}
	}
	return tx.Commit(ctx)
}

// SetMerchantOrigins makes origins (merchant ID to browser origins) the only origins allowed to call the payment-token
// route, in one transaction. A merchant left out gets none; an unknown merchant is an error.
func SetMerchantOrigins(ctx context.Context, pool *pgxpool.Pool, origins map[string][]string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	if err := q.ClearMerchantOrigins(ctx); err != nil {
		return err
	}
	for id, list := range origins {
		n, err := q.SetMerchantOrigins(ctx, db.SetMerchantOriginsParams{Origins: list, MerchantID: id})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("merchant origins: %q is not a known merchant", id)
		}
	}
	return tx.Commit(ctx)
}

// ValidLifecycleID reports whether s is a lifecycle ID: fifteen digits.
func ValidLifecycleID(s string) bool { return digits(s, 15, 15) }
