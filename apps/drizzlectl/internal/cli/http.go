package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

const maxReply = 1 << 20

// apiError is a refusal from accounts-api ({"reason","message"}) or network-sim ({"error","message"}).
type apiError struct {
	status        int
	code, message string
	hadSession    bool
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("%s: %s (HTTP %d)", e.code, e.message, e.status)
	if e.status == http.StatusUnauthorized && e.hadSession {
		s += "; run drizzlectl login again"
	}
	return s
}

// call sends one JSON request and decodes a 2xx reply into out. An error never repeats the request body, which may hold
// a password or a card number. idemKey is sent as Idempotency-Key when set.
func (a *app) call(ctx context.Context, method, url, bearer, idemKey string, in, out any) error {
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
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, req.URL.Path, err)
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
		return &apiError{status: resp.StatusCode, code: code, message: refusal.Message, hadSession: bearer != ""}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: the reply is not the expected JSON", method, req.URL.Path)
	}
	return nil
}

func (a *app) sessionPath() string { return filepath.Join(a.ConfigDir, "session.json") }

// saveSession keeps the JWT readable by the owner only.
func (a *app) saveSession(jwt string) error {
	if err := os.MkdirAll(a.ConfigDir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(map[string]string{"access_token": jwt})
	if err != nil {
		return err
	}
	if err := os.WriteFile(a.sessionPath(), b, 0o600); err != nil {
		return err
	}
	return os.Chmod(a.sessionPath(), 0o600)
}

func (a *app) loadSession() (string, error) {
	b, err := os.ReadFile(a.sessionPath())
	if os.IsNotExist(err) {
		return "", fmt.Errorf("not logged in: run drizzlectl login")
	}
	if err != nil {
		return "", err
	}
	var s struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(b, &s); err != nil || s.AccessToken == "" {
		return "", fmt.Errorf("the session file %s is unreadable: run drizzlectl login", a.sessionPath())
	}
	return s.AccessToken, nil
}
