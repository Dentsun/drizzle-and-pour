package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/jsonapi"
)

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

// call is jsonapi.Call with a refusal turned into an apiError, which adds the "login again" hint on a 401.
func (a *app) call(ctx context.Context, method, url, bearer, idemKey string, in, out any) error {
	err := jsonapi.Call(ctx, a.HTTP, method, url, bearer, idemKey, in, out)
	var r *jsonapi.Refusal
	if errors.As(err, &r) {
		return &apiError{status: r.Status, code: r.Code, message: r.Message, hadSession: bearer != ""}
	}
	return err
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
