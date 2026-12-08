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
	_, err := CallStatus(ctx, hc, method, url, bearer, idemKey, in, out)
	return err
}

// CallStatus is Call that also returns a 2xx reply's status, for a caller that tells a new resource (201) from the
// repeat of one (200).
func CallStatus(ctx context.Context, hc *http.Client, method, url, bearer, idemKey string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, err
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
	return Do(hc, req, out)
}

// Do sends a request the caller built, such as a form post, and reads the reply as Call does.
func Do(hc *http.Client, req *http.Request, out any) (int, error) {
	route := req.Method + " " + req.URL.Path
	resp, err := hc.Do(req) //nolint:gosec // G704: the URL is a service address the operator configured
	if err != nil {
		return 0, fmt.Errorf("%s: %w", route, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return 0, err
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
		return resp.StatusCode, &Refusal{Route: route, Status: resp.StatusCode, Code: code, Message: refusal.Message}
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("%s: the reply is not the expected JSON", route)
	}
	return resp.StatusCode, nil
}
