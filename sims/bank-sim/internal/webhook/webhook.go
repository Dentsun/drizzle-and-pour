// Package webhook sends bank-sim's ACH webhooks to accounts-api. Each transfer and each return has one delivery row,
// written with the entry it announces; the sender repeats it until accounts-api answers 2xx (ADR 0089).
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/db"
)

// Deposit is the body of an inbound transfer's webhook.
type Deposit struct {
	Type           string `json:"type"`
	BankTransferID string `json:"bank_transfer_id"`
	AccountID      string `json:"account_id"`
	AmountMinor    int64  `json:"amount_minor"`
}

// Return is the body of a return's webhook.
type Return struct {
	Type        string `json:"type"`
	ReturnID    string `json:"return_id"`
	ReturnOf    string `json:"return_of"`
	AmountMinor int64  `json:"amount_minor"`
}

// Sign is the X-Drizzle-Signature value: "sha256=" and the lowercase hex of HMAC-SHA256 over the raw body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

const (
	maxBackoff   = 30 * time.Second
	postTimeout  = 5 * time.Second
	maxReplyRead = 4 << 10
)

// Sender delivers the pending webhooks. Run it once per process.
type Sender struct {
	// Backoff is how long a delivery waits after its attempts-th failure; tests set it short.
	Backoff func(attempts int32) time.Duration

	q      *db.Queries
	clock  clock.Clock
	client *http.Client
	url    string
	secret string
	mu     sync.Mutex // one pass at a time, so a row is never in flight twice
}

// New builds a sender that posts to url and signs with secret. pool is the bank_sim_app pool.
func New(pool *pgxpool.Pool, clk clock.Clock, url, secret string) *Sender {
	return &Sender{
		Backoff: func(attempts int32) time.Duration { return min(time.Second<<min(attempts, 5), maxBackoff) },
		q:       db.New(pool),
		clock:   clk,
		url:     url,
		secret:  secret,
		client: &http.Client{
			Timeout:       postTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Run delivers what is due every interval until ctx ends.
func (s *Sender) Run(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if _, err := s.DeliverDue(ctx); err != nil && ctx.Err() == nil {
			slog.Error("bank-sim: webhook pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type outcome int

const (
	delivered outcome = iota
	retry
	refused
)

// DeliverDue makes one attempt at every pending delivery whose time has come and returns how many it attempted.
func (s *Sender) DeliverDue(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	due, err := s.q.DueDeliveries(ctx, now)
	if err != nil {
		return 0, err
	}
	f, err := s.q.GetFaults(ctx)
	if err != nil {
		return 0, err
	}
	for _, d := range due {
		sends := 1
		if f.DuplicateWebhook {
			sends = 2
		}
		got, detail := s.attempt(ctx, d.Body, sends)
		switch got {
		case delivered:
			err = s.q.MarkDelivered(ctx, db.MarkDeliveredParams{Now: now, ID: d.ID})
		case retry:
			err = s.q.RetryDelivery(ctx, db.RetryDeliveryParams{NextAttemptAt: now.Add(s.Backoff(d.Attempts)), LastError: detail, Now: now, ID: d.ID})
		default:
			err = s.q.FailDelivery(ctx, db.FailDeliveryParams{LastError: detail, Now: now, ID: d.ID})
		}
		if err != nil {
			return len(due), err
		}
	}
	return len(due), nil
}

// attempt posts body sends times. One 2xx delivers it; otherwise any retryable answer keeps it pending.
func (s *Sender) attempt(ctx context.Context, body []byte, sends int) (outcome, string) {
	result, detail, ok := refused, "", false
	for range sends {
		got, d := s.post(ctx, body)
		ok = ok || got == delivered
		if got != delivered && (detail == "" || got == retry) {
			result, detail = got, d
		}
	}
	if ok {
		return delivered, ""
	}
	return result, detail
}

func (s *Sender) post(ctx context.Context, body []byte) (outcome, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return refused, "the request could not be built"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Drizzle-Signature", Sign(s.secret, body))
	resp, err := s.client.Do(req)
	if err != nil {
		return retry, "no answer from accounts-api"
	}
	defer func() { _ = resp.Body.Close() }()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReplyRead))
	switch {
	case resp.StatusCode/100 == 2:
		return delivered, ""
	case resp.StatusCode/100 == 5, resp.StatusCode == http.StatusUnprocessableEntity && unknownTransfer(reply):
		return retry, fmt.Sprintf("accounts-api answered %d", resp.StatusCode)
	}
	return refused, fmt.Sprintf("accounts-api answered %d", resp.StatusCode)
}

// unknownTransfer is a return that arrived before its deposit, which the next attempt may find applied. accounts-api
// names the reason in "reason".
func unknownTransfer(reply []byte) bool {
	var e struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(reply, &e) == nil && e.Reason == "unknown_transfer"
}
