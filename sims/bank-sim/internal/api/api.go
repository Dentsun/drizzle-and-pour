// Package api is bank-sim's HTTP API (api/bank-sim.openapi.yaml): transfers and returns (each sends a webhook), debits,
// the statement and the fault switches. Retries are made safe by the store: an Idempotency-Key, or the return's own ID.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/faults"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/store"
)

const maxBody = 1 << 20

// Handler serves the API.
type Handler struct{ store *store.Store }

// New builds the handler.
func New(s *store.Store) *Handler { return &Handler{store: s} }

// Routes is the router. Every route but the fault switches waits slow_ms first.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/transfers", h.slow(h.createTransfer))
	mux.HandleFunc("GET /v1/transfers/{id}", h.slow(h.getTransfer))
	mux.HandleFunc("POST /v1/returns", h.slow(h.createReturn))
	mux.HandleFunc("POST /v1/debits", h.slow(h.createDebit))
	mux.HandleFunc("GET /v1/statements/{date}", h.slow(h.getStatement))
	mux.HandleFunc("PUT /v1/faults", h.putFaults)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such route")
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status, b = http.StatusInternalServerError, []byte(`{"error":"internal_error","message":"the reply could not be encoded"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func invalid(w http.ResponseWriter, message string) {
	writeError(w, http.StatusBadRequest, "invalid_request", message)
}

// failure maps what the store returns to the contract's error codes.
func failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "transfer_id names no transfer")
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, store.ErrAlreadyReturned):
		writeError(w, http.StatusConflict, "already_returned", err.Error())
	case errors.Is(err, store.ErrInsufficientFunds):
		writeError(w, http.StatusUnprocessableEntity, "insufficient_funds", err.Error())
	case errors.Is(err, store.ErrBankUnavailable):
		writeError(w, http.StatusServiceUnavailable, "bank_unavailable", err.Error())
	default:
		slog.Error("bank-sim request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "the request failed")
	}
}

// decode reads one JSON object into v and refuses unknown fields; it answers 400 itself when the body is not one.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err = dec.Decode(v); err == nil && dec.More() {
			err = errors.New("more than one JSON value")
		}
	}
	if err != nil {
		invalid(w, "the body is not the expected JSON object")
		return false
	}
	return true
}

// idempotencyKey reads the required header: 1 to 255 printable ASCII characters.
func idempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.Header.Get("Idempotency-Key")
	if n := len(key); n < 1 || n > 255 || strings.ContainsFunc(key, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		invalid(w, "Idempotency-Key is required: 1 to 255 printable ASCII characters")
		return "", false
	}
	return key, true
}

func validID(s string) bool { return len(s) >= 1 && len(s) <= 255 }

// slow waits the slow_ms fault before the route runs.
func (h *Handler) slow(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if f, err := h.store.Faults(r.Context()); err == nil && f.SlowMS > 0 {
			select {
			case <-time.After(time.Duration(f.SlowMS) * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		next(w, r)
	}
}

func createdOrRepeat(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

func (h *Handler) createTransfer(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	var in struct {
		AccountID   uuid.UUID `json:"account_id"`
		AmountMinor int64     `json:"amount_minor"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.AccountID == uuid.Nil || in.AmountMinor < 1 {
		invalid(w, "account_id is required and amount_minor must be at least 1")
		return
	}
	out, created, err := h.store.CreateTransfer(r.Context(), key, in.AccountID, in.AmountMinor)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, createdOrRepeat(created), out)
}

// getTransfer is a pure read: it creates nothing and sends no webhook, so a poll of it can never move money.
func (h *Handler) getTransfer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		invalid(w, "the transfer ID is 1 to 255 characters")
		return
	}
	out, err := h.store.GetTransfer(r.Context(), id)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) createReturn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TransferID string `json:"transfer_id"`
		ReturnID   string `json:"return_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validID(in.TransferID) || !validID(in.ReturnID) {
		invalid(w, "transfer_id and return_id are required, at most 255 characters")
		return
	}
	out, created, err := h.store.CreateReturn(r.Context(), in.ReturnID, in.TransferID)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, createdOrRepeat(created), out)
}

func (h *Handler) createDebit(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	var in struct {
		AmountMinor int64 `json:"amount_minor"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.AmountMinor < 1 {
		invalid(w, "amount_minor must be at least 1")
		return
	}
	out, created, err := h.store.CreateDebit(r.Context(), key, in.AmountMinor)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, createdOrRepeat(created), out)
}

func (h *Handler) getStatement(w http.ResponseWriter, r *http.Request) {
	date, err := time.Parse(time.DateOnly, r.PathValue("date"))
	if err != nil {
		invalid(w, "date must be YYYY-MM-DD")
		return
	}
	out, err := h.store.Statement(r.Context(), date)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// putFaults replaces the switches, so repeating it changes nothing. A switch left out is off.
func (h *Handler) putFaults(w http.ResponseWriter, r *http.Request) {
	var in faults.Faults
	if !decode(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		invalid(w, err.Error())
		return
	}
	out, err := h.store.PutFaults(r.Context(), in)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
