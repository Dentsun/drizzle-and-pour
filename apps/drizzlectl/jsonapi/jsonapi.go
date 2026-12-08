// Package jsonapi sends the JSON requests drizzlectl and its card scenarios make to accounts-api and network-sim.
package jsonapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

const maxReply = 1 << 20

// Refusal is a non-2xx reply from accounts-api ({"reason","message"}) or network-sim ({"error","message"}).
type Refusal struct {
	Route         string // method and path, for example "POST /v1/refunds"
	Status        int
	Code, Message string
}

func (r *Refusal) Error() string {
	if r.Message == "" {
		return fmt.Sprintf("%s: %s (HTTP %d)", r.Route, r.Code, r.Status)
	}
	return fmt.Sprintf("%s: %s: %s (HTTP %d)", r.Route, r.Code, r.Message, r.Status)
}

// Call sends one JSON request and decodes a 2xx reply into out; any other status is a *Refusal. An error never repeats
// the request body, which may hold a password or a card number. bearer and idemKey are sent when set.
func Call(ctx context.Context, hc *http.Client, method, url, bearer, idemKey string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	route := method + " " + req.URL.Path
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", route, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var refusal struct{ Reason, Error, Message string }
		_ = json.Unmarshal(raw, &refusal)
		code := refusal.Reason
		if code == "" {
			code = refusal.Error
		}
		if code == "" {
			code = http.StatusText(resp.StatusCode)
		}
		return &Refusal{Route: route, Status: resp.StatusCode, Code: code, Message: refusal.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: the reply is not the expected JSON", route)
	}
	return nil
}
