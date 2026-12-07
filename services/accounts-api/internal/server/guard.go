package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// publicRoutes are the only routes served without a bearer token ("METHOD pattern"). Everything else is denied by
// default: oapi-codegen v2.9.0 leaves no security marker in its chi output, so the list lives here. The token exchange
// is public because it authenticates the client itself, with HTTP Basic, and the bank webhook because its body is signed.
var publicRoutes = map[string]bool{
	"POST /v1/customers":     true,
	"POST /v1/sessions":      true,
	"POST /v1/oauth/token":   true,
	"POST /v1/webhooks/bank": true,
}

// subaccountsScope is the one client scope (ADR 0051).
const subaccountsScope = "sub-accounts"

// clientRoutes are the routes a client token with the sub-accounts scope may call: the sub-account API and reading the account.
// A client token on any other route is 403, and a customer token works on every route.
var clientRoutes = map[string]bool{
	"GET /v1/me":                             true,
	"GET /v1/accounts/{id}":                  true,
	"POST /v1/accounts/{id}/sub-accounts":    true,
	"GET /v1/accounts/{id}/sub-accounts":     true,
	"GET /v1/sub-accounts/{id}":              true,
	"GET /v1/sub-accounts/{id}/transactions": true,
	"PATCH /v1/sub-accounts/{id}":            true,
	"DELETE /v1/sub-accounts/{id}":           true,
	"POST /v1/sub-accounts/{id}/allocations": true,
	"POST /v1/sub-accounts/{id}/returns":     true,
	"POST /v1/sub-accounts/{id}/card":        true,
}

// guard answers 401 unless the route is public or the bearer token verifies, and 403 when a client token meets a route
// that is not for clients. It puts the token's principal in the context.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + chi.RouteContext(r.Context()).RoutePattern()
		if publicRoutes[route] {
			next.ServeHTTP(w, r)
			return
		}
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "a bearer token is required")
			return
		}
		p, err := s.tokens.Verify(raw)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "the token is invalid or expired")
			return
		}
		if p.IsClient() {
			if !clientRoutes[route] || !p.HasScope(subaccountsScope) {
				writeError(w, http.StatusForbidden, "forbidden", "this token cannot call this route")
				return
			}
			slog.Info("api client request", "client_id", p.ClientID, "method", r.Method, "route", chi.RouteContext(r.Context()).RoutePattern())
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}
