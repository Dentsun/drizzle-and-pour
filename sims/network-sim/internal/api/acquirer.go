package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

// The acquirer API for outside merchants (ADR 0050; the contract is api/acquirer.openapi.yaml). It shares the control
// API's claim-and-store machinery. Differences: the idempotency scope names the merchant and the operation, the
// checks run in the contract's order (API key, key header, body, merchant match, then the claim), and every failure is
// one of the contract's error codes.

func (h *Handler) acquirerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/acquirer/payment_tokens", h.createPaymentToken)
	mux.HandleFunc("OPTIONS /v1/acquirer/payment_tokens", h.paymentTokenPreflight)
	mux.HandleFunc("POST /v1/acquirer/authorizations", h.acquirerAuthorize)
	mux.HandleFunc("POST /v1/acquirer/reversals", h.acquirerReverse)
	mux.HandleFunc("POST /v1/acquirer/captures", h.acquirerCapture)
	mux.HandleFunc("POST /v1/acquirer/refunds", h.acquirerRefund)
	mux.HandleFunc("GET /v1/acquirer/payouts", h.acquirerPayouts)
}

// Sweep deletes stored replies whose token has expired: such a reply holds the token itself.
func (h *Handler) Sweep(ctx context.Context) error {
	now := h.clock.Now()
	return h.q.SweepExpiredReplies(ctx, &now)
}

// RunSweep calls Sweep every interval until ctx ends, so an idle simulator still drops expired token replies.
func (h *Handler) RunSweep(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := h.Sweep(ctx); err != nil {
				slog.Error("sweep of expired token replies failed", "err", err)
			}
		}
	}
}

// acquirerFailure maps what the simulator returns to the contract's closed set of error codes. Anything unexpected is
// 503 acquirer_unavailable.
func acquirerFailure(err error) reply {
	switch {
	case errors.Is(err, sim.ErrInvalid):
		return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, sim.ErrNotFound):
		return errorReply(http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, sim.ErrInvalidState):
		return errorReply(http.StatusConflict, "invalid_state", err.Error())
	case errors.Is(err, sim.ErrIdempotencyConflict):
		return errorReply(http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, sim.ErrAmountExceedsLimit):
		return errorReply(http.StatusUnprocessableEntity, "amount_exceeds_limit", err.Error())
	case errors.Is(err, sim.ErrTokenRejected):
		return errorReply(http.StatusUnprocessableEntity, "token_rejected", err.Error())
	case errors.Is(err, sim.ErrUnknownMerchant):
		return errorReply(http.StatusUnprocessableEntity, "unknown_merchant", err.Error())
	case errors.Is(err, sim.ErrInvalidCard):
		return errorReply(http.StatusUnprocessableEntity, "invalid_card", err.Error())
	}
	slog.Error("acquirer request failed", "err", err)
	return unavailable()
}

func unavailable() reply {
	return errorReply(http.StatusServiceUnavailable, "acquirer_unavailable", "the network is not available, try again")
}

// merchantOfKey answers 401 unless the bearer key is a merchant's.
func (h *Handler) merchantOfKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && raw != "" {
		switch id, err := h.sim.MerchantForKey(r.Context(), raw); {
		case err == nil:
			noteMerchant(r, id)
			return id, true
		case !errors.Is(err, sim.ErrNotFound):
			write(w, acquirerFailure(err), false)
			return "", false
		}
	}
	write(w, errorReply(http.StatusUnauthorized, "unauthorized", "missing or unknown merchant API key"), false)
	return "", false
}

// acquirerCall reads the Idempotency-Key header and the body, and answers 400 for either being unusable.
func (h *Handler) acquirerCall(w http.ResponseWriter, r *http.Request) (key string, body []byte, ok bool) {
	key = r.Header.Get("Idempotency-Key")
	if k := len(key); k < 1 || k > 255 || strings.ContainsFunc(key, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "Idempotency-Key is required: 1 to 255 printable ASCII characters"), false)
		return "", nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the body could not be read"), false)
		return "", nil, false
	}
	return key, body, true
}

// acquirerRun runs exec once per (merchant, operation, key) and replays its 2xx reply. A 5xx that is not the contract's
// 503 (a failed claim read, a cancelled wait) is reported as 503 acquirer_unavailable.
func (h *Handler) acquirerRun(w http.ResponseWriter, r *http.Request, merchant, operation, key string, body []byte, expiresAt *time.Time, exec func(context.Context) reply) {
	fp, err := fingerprint(body)
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the body is not JSON"), false)
		return
	}
	got, replayed := h.run(r.Context(), "acquirer:"+merchant+":"+operation, key, fp, expiresAt, exec)
	if got.status >= 500 {
		got = unavailable()
	}
	write(w, got, replayed)
}

type tokenReply struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (h *Handler) createPaymentToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Origin")
	key, body, ok := h.acquirerCall(w, r)
	if !ok {
		return
	}
	var in sim.TokenRequest
	err := decodeStrict(body, &in)
	merchant := in.Allowance.MerchantID
	if err != nil || !sim.ValidMerchantID(merchant) {
		merchant = "" // only a well-formed ID keys the rate limit and goes into the log
	}
	noteMerchant(r, merchant)
	if !h.admitToken(w, r, merchant) {
		return
	}
	if err == nil {
		err = in.Validate(h.clock.Now())
	}
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", strings.TrimPrefix(err.Error(), "invalid request: ")), false)
		return
	}
	if err := h.Sweep(r.Context()); err != nil {
		slog.Error("sweep of expired token replies failed", "err", err)
	}
	expires := in.Allowance.ExpiresAt.UTC()
	h.acquirerRun(w, r, in.Allowance.MerchantID, "payment_tokens", key, body, &expires, func(ctx context.Context) reply {
		token, err := h.sim.CreatePaymentToken(ctx, in)
		if err != nil {
			return acquirerFailure(err)
		}
		return jsonReply(http.StatusCreated, tokenReply{Token: token, ExpiresAt: expires})
	})
}

type authorizationReply struct {
	Approved     bool   `json:"approved"`
	ResponseCode string `json:"response_code"`
	ApprovalCode string `json:"approval_code,omitempty"`
	LifecycleID  string `json:"lifecycle_id"`
}

func (h *Handler) acquirerAuthorize(w http.ResponseWriter, r *http.Request) {
	merchant, ok := h.merchantOfKey(w, r)
	if !ok {
		return
	}
	key, body, ok := h.acquirerCall(w, r)
	if !ok {
		return
	}
	var in sim.TokenAuthRequest
	err := decodeStrict(body, &in)
	if err == nil {
		err = in.Validate()
	}
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", strings.TrimPrefix(err.Error(), "invalid request: ")), false)
		return
	}
	if in.MerchantID != merchant {
		write(w, errorReply(http.StatusForbidden, "merchant_mismatch", "merchant_id does not match the API key"), false)
		return
	}
	h.acquirerRun(w, r, merchant, "authorizations", key, body, nil, func(ctx context.Context) reply {
		out, err := h.sim.AuthorizeToken(ctx, in, "acquirer:"+merchant+":authorizations|"+key)
		if err != nil {
			return acquirerFailure(err)
		}
		code := out.ResponseCode
		if out.TimedOut {
			code = "91"
		}
		res := authorizationReply{Approved: code == "00", ResponseCode: code, LifecycleID: out.LifecycleID}
		if res.Approved {
			res.ApprovalCode = out.ApprovalCode
		}
		return jsonReply(http.StatusOK, res)
	})
}

func (h *Handler) acquirerReverse(w http.ResponseWriter, r *http.Request) {
	merchant, ok := h.merchantOfKey(w, r)
	if !ok {
		return
	}
	key, body, ok := h.acquirerCall(w, r)
	if !ok {
		return
	}
	var in struct {
		LifecycleID string `json:"lifecycle_id"`
	}
	err := decodeStrict(body, &in)
	if err == nil && !sim.ValidLifecycleID(in.LifecycleID) {
		err = errors.New("lifecycle_id must be 15 digits")
	}
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", err.Error()), false)
		return
	}
	h.acquirerRun(w, r, merchant, "reversals", key, body, nil, func(ctx context.Context) reply {
		out, err := h.sim.ReverseForMerchant(ctx, merchant, in.LifecycleID)
		if err != nil {
			return acquirerFailure(err)
		}
		if out.TimedOut { // no 0410: not stored, so the same key sends the 0400 again
			return unavailable()
		}
		return jsonReply(http.StatusOK, map[string]string{"response_code": out.ResponseCode})
	})
}

// acquirerQueue is the shared front of the two routes that queue a record for the open day. The record's source is the
// merchant, the operation and the key, so a retry that re-runs the work returns the record it made.
func (h *Handler) acquirerQueue(w http.ResponseWriter, r *http.Request, operation string, in any, queue func(ctx context.Context, merchant, source string) (any, error)) {
	merchant, ok := h.merchantOfKey(w, r)
	if !ok {
		return
	}
	key, body, ok := h.acquirerCall(w, r)
	if !ok {
		return
	}
	if err := decodeStrict(body, in); err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", err.Error()), false)
		return
	}
	h.acquirerRun(w, r, merchant, operation, key, body, nil, func(ctx context.Context) reply {
		out, err := queue(ctx, merchant, "acquirer:"+merchant+":"+operation+"|"+key)
		if err != nil {
			return acquirerFailure(err)
		}
		return jsonReply(http.StatusCreated, out)
	})
}

func (h *Handler) acquirerCapture(w http.ResponseWriter, r *http.Request) {
	var in sim.CaptureRequest
	h.acquirerQueue(w, r, "captures", &in, func(ctx context.Context, merchant, source string) (any, error) {
		q, err := h.sim.QueueCapture(ctx, source, merchant, in, true)
		return captureReply(q), err
	})
}

func (h *Handler) acquirerRefund(w http.ResponseWriter, r *http.Request) {
	var in sim.RefundRequest
	h.acquirerQueue(w, r, "refunds", &in, func(ctx context.Context, merchant, source string) (any, error) {
		q, err := h.sim.QueueRefund(ctx, source, merchant, in)
		return refundReply(q), err
	})
}

// maxPayoutRange is the most days, both ends included, one payout list may cover.
const maxPayoutRange = 31

type payoutList struct {
	Payouts []sim.Payout `json:"payouts"`
}

// acquirerPayouts lists the key's merchant's payouts over a range of business dates. A read: no Idempotency-Key.
func (h *Handler) acquirerPayouts(w http.ResponseWriter, r *http.Request) {
	merchant, ok := h.merchantOfKey(w, r)
	if !ok {
		return
	}
	from, errFrom := time.Parse(time.DateOnly, r.URL.Query().Get("from"))
	to, errTo := time.Parse(time.DateOnly, r.URL.Query().Get("to"))
	switch {
	case errFrom != nil || errTo != nil:
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "from and to are required, each a date YYYY-MM-DD"), false)
		return
	case to.Before(from):
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "to must not be before from"), false)
		return
	case to.Sub(from) >= maxPayoutRange*24*time.Hour:
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the range is at most 31 days"), false)
		return
	}
	payouts, err := h.sim.Payouts(r.Context(), merchant, from, to)
	if err != nil {
		write(w, acquirerFailure(err), false)
		return
	}
	write(w, jsonReply(http.StatusOK, payoutList{Payouts: payouts}), false)
}
