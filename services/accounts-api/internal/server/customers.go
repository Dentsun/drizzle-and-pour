package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

const (
	maxEmailLen       = 254
	minPasswordLen    = 8
	maxPasswordLen    = 128
	maxIdempotencyKey = 255
)

// accountIDNamespace derives an account's ID from the sign-up's idempotency key, so a retry after a failure between
// the ledger call and the commit names the same ledger account instead of minting a second one (ADR 0040).
var accountIDNamespace = uuid.MustParse("6f1e0c52-3b0a-4d7e-9a53-2f6a8b1c7d40")

// refusal is a failed request: the reply that rolls the transaction back.
type refusal struct {
	status  int
	reason  string
	message string
}

func (f refusal) write(w http.ResponseWriter) { writeError(w, f.status, f.reason, f.message) }

func internalFailure(op string, err error) *refusal {
	slog.Error("accounts-api request failed", "op", op, "err", err)
	return &refusal{http.StatusInternalServerError, "internal_error", "internal error"}
}

// ledgerFailure answers a failed ledger call: a ledger that cannot be reached is 503, anything else a bug here.
func ledgerFailure(op string, err error) *refusal { return upstreamFailure("ledger", op, err) }

// upstreamFailure answers a failed gRPC call to service: one that cannot be reached is 503 <service>_unavailable,
// anything else a bug here.
func upstreamFailure(service, op string, err error) *refusal {
	reason := service + "_unavailable"
	switch status.Code(err) {
	case codes.Canceled:
		slog.Info(service+" call cancelled, the client left", "op", op)
		return &refusal{http.StatusServiceUnavailable, reason, "the request was cancelled"}
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted:
		slog.Warn(service+" unavailable", "op", op, "code", status.Code(err).String())
		return &refusal{http.StatusServiceUnavailable, reason, "the " + service + " is unavailable, retry"}
	}
	return internalFailure(op, err)
}

// validIdempotencyKey is printable ASCII: the key is stored in a text column, which refuses bytes that are not UTF-8.
func validIdempotencyKey(key string) bool {
	if len(key) < 1 || len(key) > maxIdempotencyKey {
		return false
	}
	for i := range len(key) {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

func ledgerCode(accountID uuid.UUID) string { return "customer:" + accountID.String() }

// normalizeEmail lowercases a bare address and refuses non-ASCII ones: Go's ToLower and Postgres lower() disagree on
// some characters, and the column check would turn that into a 500.
func normalizeEmail(s string) (string, bool) {
	if !isASCII(s) {
		return "", false
	}
	e := strings.ToLower(strings.TrimSpace(s))
	addr, err := mail.ParseAddress(e)
	return e, err == nil && addr.Address == e && len(e) <= maxEmailLen
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

// fingerprint identifies a sign-up body for the idempotency check. It is an HMAC because the body holds the password.
// The display name is appended only when there is one, so a fingerprint stored for a sign-up without a name stays valid.
func (s *Server) fingerprint(email, password string, displayName *string) []byte {
	mac := hmac.New(sha256.New, s.fingerprintKey)
	mac.Write([]byte(email))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	if displayName != nil {
		mac.Write([]byte{0})
		mac.Write([]byte(*displayName))
	}
	return mac.Sum(nil)
}

// CreateCustomer signs a customer up. The key claim, the customer row, the ledger account, the account row and the
// stored reply share one transaction, and the HTTP reply is written after the commit (ADR 0040).
func (s *Server) CreateCustomer(w http.ResponseWriter, r *http.Request, params api.CreateCustomerParams) {
	// First, so a refused sign-up hashes nothing and stores nothing, its key included.
	if limited(w, s.signUps, ratelimit.ClientIP(r, s.trusted)) {
		return
	}
	key := params.IdempotencyKey
	if !validIdempotencyKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	var body api.SignUp
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	email, ok := normalizeEmail(body.Email)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "email is not a valid address")
		return
	}
	if n := len(body.Password); n < minPasswordLen || n > maxPasswordLen {
		writeError(w, http.StatusBadRequest, "invalid_request", "password must be 8 to 128 bytes")
		return
	}

	var displayName *string
	if body.DisplayName != nil {
		name := strings.TrimSpace(*body.DisplayName)
		if !validName(name) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_display_name", "display_name must be 1 to 100 characters with no control characters")
			return
		}
		displayName = &name
	}

	ctx := r.Context()
	// Hashed before the transaction: waiting for a hash slot must not hold a pool connection or the key's row lock.
	// A replay wastes one hash, which costs less than a held connection.
	hash, err := s.hasher.Hash(ctx, body.Password)
	if err != nil {
		internalFailure("hash password", err).write(w)
		return
	}
	s.idempotent(w, r, signUpScope, key, s.fingerprint(email, body.Password, displayName), func(ctx context.Context, tx pgx.Tx, q *db.Queries) (outcome, *refusal) {
		reply, fail := s.signUp(ctx, tx, q, key, email, hash, displayName)
		return outcome{status: http.StatusCreated, stored: reply}, fail
	})
}

// signUp does the work of a first request and returns the reply body. A failure leaves the transaction to roll back,
// so a refused sign-up stores nothing and its key stays free.
func (s *Server) signUp(ctx context.Context, tx pgx.Tx, q *db.Queries, key, email, hash string, displayName *string) ([]byte, *refusal) {
	customerID, err := q.CreateCustomer(ctx, db.CreateCustomerParams{Email: email, PasswordHash: hash, DisplayName: displayName})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &refusal{http.StatusConflict, "email_taken", "an account with this email already exists"}
	}
	if err != nil {
		return nil, internalFailure("create customer", err)
	}
	accountID := uuid.NewSHA1(accountIDNamespace, []byte(key))
	ledgerCtx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	created, err := s.ledger.CreateAccount(ledgerCtx, &ledgerv1.CreateAccountRequest{Code: ledgerCode(accountID)})
	if err != nil {
		return nil, ledgerFailure("ledger create account", err)
	}
	ledgerID, err := uuid.Parse(created.GetAccount().GetId())
	if err != nil {
		return nil, internalFailure("ledger account id", err)
	}
	if err := q.CreateAccount(ctx, db.CreateAccountParams{ID: accountID, CustomerID: customerID, LedgerAccountID: ledgerID}); err != nil {
		return nil, internalFailure("create account", err)
	}
	if err := s.publish(ctx, tx, aggregateAccount, accountID.String(), "account.created", &eventsv1.AccountCreated{
		AccountId: accountID.String(), CustomerId: customerID.String(), LedgerAccountId: ledgerID.String(), Mode: "usd",
	}); err != nil {
		return nil, internalFailure("publish account.created", err)
	}
	reply, err := json.Marshal(api.Customer{CustomerId: customerID, AccountId: accountID, Email: email, DisplayName: displayName})
	if err != nil {
		return nil, internalFailure("encode reply", err)
	}
	return reply, nil
}
