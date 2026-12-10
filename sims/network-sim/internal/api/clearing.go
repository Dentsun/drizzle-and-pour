package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

// The control API's clearing routes (ADR 0063): queue a capture, refund or force-post for the open business date, close
// the day, read its file and advice, and flip the interchange switch. The queueing and close routes take an
// Idempotency-Key like every other POST, and what they queue is keyed by it as well.

func (h *Handler) clearingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/captures", h.capture)
	mux.HandleFunc("POST /v1/refunds", h.refund)
	mux.HandleFunc("POST /v1/force-posts", h.forcePost)
	mux.HandleFunc("POST /v1/days/close", h.closeDay)
	mux.HandleFunc("GET /v1/clearing-files/{date}", h.clearingFile)
	mux.HandleFunc("GET /v1/settlement-advice/{date}", h.settlementAdvice)
	mux.HandleFunc("GET /v1/settlements/{date}", h.settlement)
	mux.HandleFunc("GET /v1/payouts", h.lifecyclePayouts)
	mux.HandleFunc("GET /v1/interchange", h.getInterchange)
	mux.HandleFunc("PUT /v1/interchange", h.putInterchange)
}

// source names a request for the record it makes: the route and the key.
func source(r *http.Request) string {
	return r.Method + " " + r.URL.Path + "|" + r.Header.Get("Idempotency-Key")
}

type captureResponse struct {
	CaptureID    string `json:"capture_id"`
	BusinessDate string `json:"business_date"`
}

type refundResponse struct {
	RefundID     string `json:"refund_id"`
	BusinessDate string `json:"business_date"`
}

type forcePostResponse struct {
	ForcePostID  string `json:"force_post_id"`
	LifecycleID  string `json:"lifecycle_id"`
	BusinessDate string `json:"business_date"`
}

func captureReply(q sim.Queued) captureResponse {
	return captureResponse{CaptureID: fmt.Sprintf("cap_%d", q.ID), BusinessDate: q.BusinessDate.Format(time.DateOnly)}
}

func refundReply(q sim.Queued) refundResponse {
	return refundResponse{RefundID: fmt.Sprintf("ref_%d", q.ID), BusinessDate: q.BusinessDate.Format(time.DateOnly)}
}

func (h *Handler) capture(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.CaptureRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		q, err := h.sim.QueueCapture(ctx, source(r), "", in, false)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusCreated, captureReply(q))
	})
}

func (h *Handler) refund(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.RefundRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		q, err := h.sim.QueueRefund(ctx, source(r), "", in)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusCreated, refundReply(q))
	})
}

func (h *Handler) forcePost(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in sim.ForcePostRequest
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		q, err := h.sim.ForcePost(ctx, source(r), in)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusCreated, forcePostResponse{
			ForcePostID: fmt.Sprintf("fp_%d", q.ID), LifecycleID: q.LifecycleID, BusinessDate: q.BusinessDate.Format(time.DateOnly),
		})
	})
}

// closeDay cuts the open date. The body is a JSON object; business_date, when given, names the date the caller means to
// close, so a retry under a new key after a lost reply cannot close the next day.
func (h *Handler) closeDay(w http.ResponseWriter, r *http.Request) {
	h.idempotent(w, r, func(ctx context.Context, body []byte) reply {
		var in struct {
			BusinessDate *string `json:"business_date"`
		}
		if err := decodeStrict(body, &in); err != nil {
			return errorReply(http.StatusBadRequest, "invalid_request", err.Error())
		}
		var expected *time.Time
		if in.BusinessDate != nil {
			d, err := time.Parse(time.DateOnly, *in.BusinessDate)
			if err != nil {
				return errorReply(http.StatusBadRequest, "invalid_request", "business_date must be YYYY-MM-DD")
			}
			expected = &d
		}
		out, err := h.sim.CloseDay(ctx, source(r), expected)
		if err != nil {
			return failure(err)
		}
		return jsonReply(http.StatusOK, out)
	})
}

func dateOf(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	d, err := time.Parse(time.DateOnly, r.PathValue("date"))
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "the date must be YYYY-MM-DD"), false)
		return time.Time{}, false
	}
	return d, true
}

// clearingFile serves the file cut for a date as JSON Lines, with the fault switches applied to the copy it sends.
func (h *Handler) clearingFile(w http.ResponseWriter, r *http.Request) {
	d, ok := dateOf(w, r)
	if !ok {
		return
	}
	b, err := h.sim.ClearingFile(r.Context(), d)
	if err != nil {
		write(w, failure(err), false)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = w.Write(b) //nolint:gosec // JSON Lines served as application/x-ndjson, never rendered as HTML
}

func (h *Handler) settlementAdvice(w http.ResponseWriter, r *http.Request) {
	d, ok := dateOf(w, r)
	if !ok {
		return
	}
	a, err := h.sim.SettlementAdvice(r.Context(), d)
	if err != nil {
		write(w, failure(err), false)
		return
	}
	write(w, jsonReply(http.StatusOK, a), false)
}

func (h *Handler) settlement(w http.ResponseWriter, r *http.Request) {
	d, ok := dateOf(w, r)
	if !ok {
		return
	}
	st, err := h.sim.Settlement(r.Context(), d)
	if err != nil {
		write(w, failure(err), false)
		return
	}
	write(w, jsonReply(http.StatusOK, st), false)
}

// lifecyclePayouts lists the payouts of one payment's clearing days, for the dashboard's ops view (ADR 0128). A read
// of the control API like the settlement above, so it takes no merchant key: the edge gates the control paths.
func (h *Handler) lifecyclePayouts(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("lifecycle_id")
	if !sim.ValidLifecycleID(id) {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", "lifecycle_id is required: 15 digits"), false)
		return
	}
	payouts, err := h.sim.PayoutsOfLifecycle(r.Context(), id)
	if err != nil {
		write(w, failure(err), false)
		return
	}
	write(w, jsonReply(http.StatusOK, map[string]any{"payouts": payouts}), false)
}

type interchangeMode struct {
	Mode string `json:"mode"`
}

func (h *Handler) getInterchange(w http.ResponseWriter, _ *http.Request) {
	write(w, jsonReply(http.StatusOK, interchangeMode{h.sim.Interchange()}), false)
}

// putInterchange sets the switch, so repeating it changes nothing.
func (h *Handler) putInterchange(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var in interchangeMode
	if err == nil {
		err = decodeStrict(body, &in)
	}
	if err == nil {
		err = h.sim.SetInterchange(in.Mode)
	}
	if err != nil {
		write(w, errorReply(http.StatusBadRequest, "invalid_request", `the body must be {"mode":"rules"}, {"mode":"flat"} or {"mode":"off"}`), false)
		return
	}
	write(w, jsonReply(http.StatusOK, in), false)
}
