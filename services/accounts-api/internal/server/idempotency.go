package server

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// signUpScope is the key scope of the public sign-up, which has no customer yet (ADR 0040).
const signUpScope = "signup"

// outcome is what a request's work produced: the status, the body kept under the key and replayed to a duplicate, and
// optionally a different body for this one reply. A card number rides in shown and is never stored (ADR 0042).
type outcome struct {
	status int
	stored []byte
	shown  []byte
}

// work is a request's effect. It runs on the request transaction and returns a refusal to roll everything back.
type work func(ctx context.Context, tx pgx.Tx, q *db.Queries) (outcome, *refusal)

// customerScope scopes an authenticated route's keys to the token's customer, the route and the resource it names, so
// one customer's key never meets another's (ADR 0042). An API client's keys are its own: two clients of one customer
// with the same key do not share a reply (ADR 0051). A customer's own scope is unchanged.
func customerScope(r *http.Request, resource uuid.UUID) string {
	who := customerFrom(r.Context()).String()
	if p := principalFrom(r.Context()); p.IsClient() {
		who += " client:" + p.ClientID.String()
	}
	return fmt.Sprintf("%s %s %s %s", who, r.Method, chi.RouteContext(r.Context()).RoutePattern(), resource)
}

// idempotent claims the key, runs do and stores its reply in one transaction, and writes the HTTP reply only after the
// commit. A duplicate that waits on the key replays the stored reply after a commit and runs do itself after a
// rollback (ADR 0040). Every query of the request must run on tx, never on a second pool connection.
func (s *Server) idempotent(w http.ResponseWriter, r *http.Request, scope, key string, fingerprint []byte, do work) {
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		internalFailure("begin", err).write(w)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)

	if _, err := q.ClaimIdempotencyKey(ctx, db.ClaimIdempotencyKeyParams{Scope: scope, Key: key, Fingerprint: fingerprint}); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			internalFailure("claim key", err).write(w)
			return
		}
		replay(ctx, w, q, scope, key, fingerprint)
		return
	}
	out, fail := do(ctx, tx, q)
	if fail != nil {
		fail.write(w)
		return
	}
	status := int16(out.status) //nolint:gosec // an HTTP status code
	if err := q.StoreIdempotentReply(ctx, db.StoreIdempotentReplyParams{Scope: scope, Key: key, StatusCode: &status, Reply: out.stored}); err != nil {
		internalFailure("store reply", err).write(w)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		internalFailure("commit", err).write(w)
		return
	}
	body := out.stored
	if out.shown != nil {
		body = out.shown
	}
	writeJSON(w, out.status, body)
}

// replay answers a key that is already stored: the stored reply for the same request, 409 for a different one.
func replay(ctx context.Context, w http.ResponseWriter, q *db.Queries, scope, key string, fingerprint []byte) {
	stored, err := q.GetIdempotencyKey(ctx, db.GetIdempotencyKeyParams{Scope: scope, Key: key})
	if err == nil && stored.StatusCode == nil {
		err = errors.New("stored key has no reply")
	}
	if err != nil {
		internalFailure("read stored reply", err).write(w)
		return
	}
	if !hmac.Equal(stored.Fingerprint, fingerprint) {
		writeError(w, http.StatusConflict, "idempotency_conflict", "this Idempotency-Key was used with a different request")
		return
	}
	w.Header().Set("Idempotent-Replayed", "true")
	writeJSON(w, int(*stored.StatusCode), stored.Reply)
}
