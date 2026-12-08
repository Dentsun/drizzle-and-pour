// Package api is network-sim's HTTP control API: send an authorization or a reversal, play a named scenario, flip a
// fault. Every POST takes an Idempotency-Key, and the reply to a request that succeeded is stored under it (ADR 0048).
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/load"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

const (
	maxBody = 1 << 20
	// A claim with no stored reply that is older than staleAfter has no live owner (a crash), so a retry takes it over.
	// A scenario of 200 taps can take over a minute, hence the length.
	defaultStaleAfter = 5 * time.Minute
	defaultPoll       = 25 * time.Millisecond
)

// Handler serves the control API.
type Handler struct {
	sim        *sim.Sim
	q          *db.Queries
	clock      clock.Clock
	staleAfter time.Duration
	poll       time.Duration
	tokens     *ratelimit.Limiter
}

// New builds the handler. pool is the network_sim_app pool the simulator uses too.
func New(s *sim.Sim, pool *pgxpool.Pool, clk clock.Clock) *Handler {
	return &Handler{sim: s, q: db.New(pool), clock: clk, staleAfter: defaultStaleAfter, poll: defaultPoll, tokens: ratelimit.New(clk, tokenBurst, tokenInterval)}
}

// Routes is the router.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/authorizations", h.authorize)
	mux.HandleFunc("POST /v1/reversals", h.reverse)
	mux.HandleFunc("POST /v1/scenarios/{name}", h.scenario)
	mux.HandleFunc("POST /v1/load", h.load)
	h.clearingRoutes(mux)
	h.acquirerRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		write(w, errorReply(http.StatusNotFound, "not_found", "no such route"), false)
	})
	mux.HandleFunc("GET /v1/faults", h.getFaults)
	mux.HandleFunc("PUT /v1/faults", h.putFaults)
	return h.logged(traced(mux))
}

type reply struct {
	status int
	body   []byte
}

func jsonReply(status int, v any) reply {
	b, err := json.Marshal(v)
	if err != nil {
		return errorReply(http.StatusInternalServerError, "internal_error", "the reply could not be encoded")
	}
	return reply{status, b}
}

func errorReply(status int, code, message string) reply {
	return jsonReply(status, map[string]string{"error": code, "message": message})
}

// failure maps what the simulator returns to the closed set of error codes. A message never repeats request content: it
// could hold a card number.
func failure(err error) reply {
	switch {
	case errors.Is(err, sim.ErrInvalid):
		return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, sim.ErrNotFound):
		return errorReply(http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, sim.ErrInvalidState):
		return errorReply(http.StatusConflict, "invalid_state", err.Error())
	case errors.Is(err, sim.ErrDateNotOpen):
		return errorReply(http.StatusConflict, "date_not_open", err.Error())
	case errors.Is(err, sim.ErrIdempotencyConflict):
		return errorReply(http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, sim.ErrAmountExceedsLimit):
		return errorReply(http.StatusUnprocessableEntity, "amount_exceeds_limit", err.Error())
	}
	slog.Error("control API request failed", "err", err)
	return errorReply(http.StatusInternalServerError, "internal_error", "the request failed")
}

func write(w http.ResponseWriter, r reply, replayed bool) {
	w.Header().Set("Content-Type", "application/json")
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

// decodeStrict reads one JSON object into v, refusing unknown fields.
func decodeStrict(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("the body is not the expected JSON object")
	}
	if dec.More() {
		return errors.New("the body has more than one JSON value")
	}
	return nil
}

// fingerprint is a hash of the body's parsed value, so key order and spacing do not make a new request.
func fingerprint(body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	return sum[:], nil
}

// idempotent reads the key and body, then runs exec once for that (scope, key) and replays its 2xx reply for a repeat.
func (h *Handler) idempotent(w http.ResponseWriter, r *http.Request, exec func(ctx context.Context, body []byte) reply) {
	key := r.Header.Get("Idempotency-Key")
	if k := len(key); k < 1 || k > 255 || strings.ContainsFunc(key, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "Idempotency-Key is required: 1 to 255 printable ASCII characters"), false)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the body could not be read"), false)
		return
	}
	fp, err := fingerprint(body)
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the body is not JSON"), false)
		return
	}
	got, replayed := h.run(r.Context(), r.Method+" "+r.URL.Path, key, fp, nil, func(ctx context.Context) reply { return exec(ctx, body) })
	write(w, got, replayed)
}

// run claims (scope, key) in a statement of its own, so no transaction stays open across the send to the issuer. The
// owner runs exec. A concurrent duplicate polls until the owner stores its reply or drops its claim, then replays or
// runs the request itself. Only 2xx replies are stored; for any other the claim is dropped and a repeat is evaluated again.
// A claim with no reply is in flight whatever body it holds, so a different body waits too and gets 409 only against a
// stored reply. expiresAt, when set, is when the stored reply must go (a token reply, which holds the token).
func (h *Handler) run(ctx context.Context, scope, key string, fp []byte, expiresAt *time.Time, exec func(context.Context) reply) (reply, bool) {
	for {
		if _, err := h.q.ClaimReply(ctx, db.ClaimReplyParams{Scope: scope, Key: key, Fingerprint: fp, Now: h.clock.Now(), ExpiresAt: expiresAt}); err == nil {
			return h.own(ctx, scope, key, exec), false
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return failure(err), false
		}
		row, err := h.q.GetReply(ctx, db.GetReplyParams{Scope: scope, Key: key})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			continue // dropped between the claim and the read
		case err != nil:
			return failure(err), false
		case row.StatusCode != nil && !bytes.Equal(row.Fingerprint, fp):
			return errorReply(http.StatusConflict, "idempotency_conflict", "this Idempotency-Key was used with a different request"), false
		case row.StatusCode != nil:
			return reply{int(*row.StatusCode), row.Body}, true
		}
		now := h.clock.Now()
		if _, err := h.q.TakeOverClaim(ctx, db.TakeOverClaimParams{Scope: scope, Key: key, Fingerprint: fp, ExpiresAt: expiresAt, Now: now, Cutoff: now.Add(-h.staleFor(scope))}); err == nil {
			return h.own(ctx, scope, key, exec), false
		}
		select {
		case <-ctx.Done():
			return errorReply(http.StatusServiceUnavailable, "request_cancelled", "the request ended before the first attempt did"), false
		case <-time.After(h.poll):
		}
	}
}

func (h *Handler) own(ctx context.Context, scope, key string, exec func(context.Context) reply) reply {
	// The caller going away must not leave the claim half done: the simulator's send and the bookkeeping finish.
	ctx = context.WithoutCancel(ctx)
	out := exec(ctx)
	if out.status/100 != 2 {
		if err := h.q.DropClaim(ctx, db.DropClaimParams{Scope: scope, Key: key}); err != nil {
			slog.Error("could not drop an idempotency claim", "err", err)
		}
		return out
	}
	status := int32(out.status) //nolint:gosec // an HTTP status
	if err := h.q.StoreReply(ctx, db.StoreReplyParams{Scope: scope, Key: key, StatusCode: &status, Body: out.body}); err != nil {
		slog.Error("could not store an idempotent reply", "err", err)
	}
	return out
}

func (h *Handler) authorize(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.AuthRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		out, err := h.sim.Authorize(ctx, in)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusOK, out)
	})
}

func (h *Handler) reverse(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.ReverseRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		out, err := h.sim.Reverse(ctx, in)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusOK, out)
	})
}

func (h *Handler) scenario(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		res, err := h.sim.RunScenario(ctx, name, body)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusOK, res)
	})
}

func (h *Handler) getFaults(w http.ResponseWriter, _ *http.Request) {
	write(w, jsonReply(http.StatusOK, h.sim.Faults()), false)
}

// putFaults replaces the switches, so repeating it changes nothing. A switch left out is off.
func (h *Handler) putFaults(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var f sim.Faults
	if err == nil {
		err = decodeStrict(body, &f)
	}
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the body must be a faults object such as {\"lose_replies\":true}"), false)
		return
	}
	if f.SlowRepliesMS < 0 || f.SlowRepliesMS > sim.MaxSlowRepliesMS {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", fmt.Sprintf("slow_replies_ms must be 0 to %d", sim.MaxSlowRepliesMS)), false)
		return
	}
	h.sim.SetFaults(f)
	write(w, jsonReply(http.StatusOK, f), false)
}

// staleFor is how old a claim with no reply must be before a retry takes it over. A load run is the one request that
// can legitimately hold a claim for minutes, so it gets its longest run on top of the ordinary window.
func (h *Handler) staleFor(scope string) time.Duration {
	if scope == "POST /v1/load" {
		return h.staleAfter + load.MaxSeconds*time.Second
	}
	return h.staleAfter
}

func (h *Handler) load(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.LoadRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		res, err := h.sim.RunLoad(ctx, in)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusOK, res)
	})
}
