package ramp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Bank debits Drizzle's bank account for an order.
type Bank interface {
	Debit(ctx context.Context, key string, amountMinor int64) error
}

// BankSim is bank-sim's HTTP client.
type BankSim struct {
	URL  string
	HTTP *http.Client
}

// NewBankSim is the client for bank-sim at url, with a 10 s timeout per call.
func NewBankSim(url string) *BankSim {
	return &BankSim{URL: url, HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Debit sends POST /v1/debits with the order key as Idempotency-Key, so a repeat takes nothing more. A 200 (a repeat)
// or 201 is done; any 4xx wraps ErrFailed and counts; a 5xx or a transport error is plain and retried.
func (b *BankSim) Debit(ctx context.Context, key string, amountMinor int64) error {
	body, err := json.Marshal(map[string]int64{"amount_minor": amountMinor})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL+"/v1/debits", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("bank-sim debit %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		return nil
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		return fmt.Errorf("%w: bank-sim debit %s answered %d %s", ErrFailed, key, resp.StatusCode, e.Error)
	default:
		return fmt.Errorf("bank-sim debit %s answered %d", key, resp.StatusCode)
	}
}
