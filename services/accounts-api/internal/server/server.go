// Package server implements accounts-api's REST handlers on the generated chi routes (ADR 0039).
package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	platformotel "github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/auth"
)

const (
	// maxBodyBytes bounds every request body.
	maxBodyBytes = 1 << 20
	// ledgerTimeout bounds each ledger call group. Sign-up makes its call inside a transaction that holds a pool
	// connection and the key's row lock, so a stalled ledger must not hold them for long.
	ledgerTimeout = 3 * time.Second
	// treasuryTimeout bounds the deposit-address call; the first one has the signer create a key.
	treasuryTimeout = 5 * time.Second
)

// Ledger is the part of the ledger's gRPC client accounts-api calls.
type Ledger interface {
	CreateAccount(ctx context.Context, in *ledgerv1.CreateAccountRequest, opts ...grpc.CallOption) (*ledgerv1.CreateAccountResponse, error)
	PostTransaction(ctx context.Context, in *ledgerv1.PostTransactionRequest, opts ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error)
	GetBalance(ctx context.Context, in *ledgerv1.GetBalanceRequest, opts ...grpc.CallOption) (*ledgerv1.GetBalanceResponse, error)
	SummarizeCustomer(ctx context.Context, in *ledgerv1.SummarizeCustomerRequest, opts ...grpc.CallOption) (*ledgerv1.SummarizeCustomerResponse, error)
	ListTransactions(ctx context.Context, in *ledgerv1.ListTransactionsRequest, opts ...grpc.CallOption) (*ledgerv1.ListTransactionsResponse, error)
	ListHolds(ctx context.Context, in *ledgerv1.ListHoldsRequest, opts ...grpc.CallOption) (*ledgerv1.ListHoldsResponse, error)
}

// Treasury is the part of treasury's gRPC client accounts-api calls: the deposit address, in usdc_visible mode only.
type Treasury interface {
	GetDepositAddress(ctx context.Context, in *treasuryv1.GetDepositAddressRequest, opts ...grpc.CallOption) (*treasuryv1.GetDepositAddressResponse, error)
}

// Server implements api.ServerInterface. Connect its pool as accounts_app, never as the table owner.
type Server struct {
	pool     *pgxpool.Pool
	ledger   Ledger
	treasury Treasury
	tokens   *auth.Tokens
	hasher   *auth.Hasher
	clock    clock.Clock
	// panKey keys the HMAC that stores a card number (DRIZZLE_PAN_HMAC_KEY); card-auth and pour use the same bytes.
	panKey []byte
	// fingerprintKey keys the HMAC that fingerprints a sign-up body, which holds the password.
	fingerprintKey []byte
	// webhookSecret keys the bank webhook's signature (DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET, ADR 0089).
	webhookSecret []byte
	// trusted, signUps, logIns and logInEmails are the limits on the two public routes that hash a password (ADR 0104).
	trusted                      []netip.Prefix
	signUps, logIns, logInEmails *ratelimit.Limiter
}

// The sign-up and log-in limits (ADR 0104). Each password hash holds 19 MiB and one of four slots, so the limits keep one
// client from starving the rest; the per-email one also bounds password guesses on one account, from any number of
// addresses. The values are not yet tested against real traffic.
const (
	// DefaultIPBurst is how many sign-ups, and separately how many log-ins, one client address may make at once.
	DefaultIPBurst = 20
	// SignUpInterval is how often an address earns one more sign-up once its burst is spent (120 an hour).
	SignUpInterval = 30 * time.Second
	// LogInInterval is how often an address earns one more log-in (10 a minute).
	LogInInterval = 6 * time.Second
	// EmailBurst log-ins per email address at once, then one every EmailInterval (2 a minute).
	EmailBurst    = 10
	EmailInterval = 30 * time.Second
)

// Edge is how the limits find and count a client.
type Edge struct {
	// TrustedProxies are the peers whose X-Forwarded-For names the client; empty keys every limit on the peer address.
	TrustedProxies []netip.Prefix
	// IPBurst replaces DefaultIPBurst when above 0. The test suites raise it: they sign every customer up from one address.
	IPBurst int
}

var _ api.ServerInterface = (*Server)(nil)

// New returns a Server. jwtKey, panKey and webhookSecret must already be checked for length (config does).
func New(pool *pgxpool.Pool, ledger Ledger, treasury Treasury, jwtKey, panKey, webhookSecret []byte, clk clock.Clock, edge Edge) (*Server, error) {
	hasher, err := auth.NewHasher()
	if err != nil {
		return nil, err
	}
	// A separate key, so the signing key never keys anything else.
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte("accounts-api idempotency fingerprint"))
	ipBurst := DefaultIPBurst
	if edge.IPBurst > 0 {
		ipBurst = edge.IPBurst
	}
	return &Server{
		pool: pool, ledger: ledger, treasury: treasury, tokens: auth.NewTokens(jwtKey, clk), hasher: hasher, clock: clk, panKey: panKey,
		fingerprintKey: mac.Sum(nil), webhookSecret: webhookSecret, trusted: edge.TrustedProxies,
		signUps: ratelimit.New(clk, ipBurst, SignUpInterval), logIns: ratelimit.New(clk, ipBurst, LogInInterval),
		logInEmails: ratelimit.New(clk, EmailBurst, EmailInterval),
	}, nil
}

// limited takes one call from key's bucket in l and, when the bucket is empty, writes 429 rate_limited with Retry-After.
func limited(w http.ResponseWriter, l *ratelimit.Limiter, key string) bool {
	wait, ok := l.Allow(key)
	if ok {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts, try again later")
	return true
}

// Handler returns the router: /healthz and /readyz are open; every /v1 route runs the auth guard before the generated
// wrapper binds parameters, so an unauthenticated call never sees a validation error.
func (s *Server) Handler(ready func(context.Context) error) http.Handler {
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such route")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
	})
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := ready(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	r.Group(func(v1 chi.Router) {
		v1.Use(limitBody, noStore, s.guard, trace)
		api.HandlerWithOptions(s, api.ChiServerOptions{BaseRouter: v1, ErrorHandlerFunc: badParameter})
		// Not generated: api/oapi-codegen.yaml says why.
		v1.Post("/v1/webhooks/bank", s.ReceiveBankWebhook)
	})
	return r
}

// noStore keeps browsers and proxies from caching a reply: some carry a full card number (ADR 0042).
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// trace starts the request's span from an incoming traceparent header (or a new trace), so the outbox rows a handler
// writes carry the trace it ran in (ADR 0031). It runs after the guard, so only a caller with a valid token can choose
// the trace; the two public routes pass the guard and do join an incoming trace.
func trace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := platformotel.ContextWithTraceparent(r.Context(), r.Header.Get("traceparent"))
		ctx, span := otel.Tracer("accounts-api").Start(ctx, r.Method+" "+chi.RouteContext(r.Context()).RoutePattern(), oteltrace.WithSpanKind(oteltrace.SpanKindServer))
		defer span.End()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func badParameter(w http.ResponseWriter, _ *http.Request, err error) {
	writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
}

// decode reads a JSON body into v, refusing unknown fields and trailing data.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("the body is not valid JSON of the expected shape")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the body has data after the JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeValue(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeJSON(w, status, body)
}

func writeError(w http.ResponseWriter, status int, reason, message string) {
	writeValue(w, status, api.Error{Reason: reason, Message: message})
}

type principalKey struct{}

func principalFrom(ctx context.Context) auth.Principal {
	p, _ := ctx.Value(principalKey{}).(auth.Principal)
	return p
}

// customerFrom is the customer the token speaks for: the customer's own, or the owner of the API client.
func customerFrom(ctx context.Context) uuid.UUID { return principalFrom(ctx).CustomerID }
