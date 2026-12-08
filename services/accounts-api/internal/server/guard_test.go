package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestGuard_DeniesEveryV1RouteExceptSignUpAndLogin(t *testing.T) {
	s, err := New(nil, nil, nil, bytes.Repeat([]byte("k"), 32), bytes.Repeat([]byte("p"), 32), bytes.Repeat([]byte("w"), 16), clock.System(), Edge{})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(nil)
	seen := 0
	err = chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(route, "/v1/") {
			return nil
		}
		seen++
		path := strings.ReplaceAll(route, "{id}", uuid.NewString())
		for name, authz := range map[string]string{"no header": "", "garbage": "Bearer not.a.jwt", "wrong scheme": "Basic abc"} {
			req := httptest.NewRequest(method, path, nil)
			if authz != "" {
				req.Header.Set("Authorization", authz)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if public := publicRoutes[method+" "+route]; public == guardRefused(rec) {
				t.Errorf("%s %s (%s): status %d, public=%v", method, route, name, rec.Code, public)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 4 {
		t.Fatalf("walked %d /v1 routes, want at least 4: the walk is not seeing the generated routes", seen)
	}
}

// guardRefused reports whether the guard itself answered: a 401 with reason unauthorized. A public route may still
// answer 401 for its own reasons, such as the token exchange's invalid_client.
func guardRefused(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusUnauthorized && strings.Contains(rec.Body.String(), `"reason":"unauthorized"`)
}

func TestOldAgentRoutes_NotFound(t *testing.T) {
	s, err := New(nil, nil, nil, bytes.Repeat([]byte("k"), 32), bytes.Repeat([]byte("p"), 32), bytes.Repeat([]byte("w"), 16), clock.System(), Edge{})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.tokens.IssueClient(uuid.New(), uuid.New(), []string{subaccountsScope})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(nil)
	id := uuid.NewString()
	for _, route := range []string{
		"POST /v1/accounts/" + id + "/agents",
		"GET /v1/accounts/" + id + "/agents",
		"GET /v1/agents/" + id,
		"PATCH /v1/agents/" + id,
		"DELETE /v1/agents/" + id,
		"GET /v1/agents/" + id + "/transactions",
		"POST /v1/agents/" + id + "/allocations",
		"POST /v1/agents/" + id + "/returns",
		"POST /v1/agents/" + id + "/card",
	} {
		method, path, _ := strings.Cut(route, " ")
		for name, authz := range map[string]string{"no header": "", "client token": "Bearer " + token} {
			req := httptest.NewRequest(method, path, nil)
			if authz != "" {
				req.Header.Set("Authorization", authz)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"reason":"not_found"`) {
				t.Errorf("%s (%s): %d %s, want 404 not_found", route, name, rec.Code, rec.Body.String())
			}
		}
	}
}
