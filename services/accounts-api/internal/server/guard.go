package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// publicRoutes are the only routes served without a token ("METHOD pattern"). Everything else is denied by default:
// oapi-codegen v2.9.0 leaves no security marker in its chi output, so the list lives here.
var publicRoutes = map[string]bool{
	"POST /v1/customers": true,
	"POST /v1/sessions":  true,
}

// guard answers 401 unless the route is public or the bearer token verifies, and puts the token's customer in the context.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicRoutes[r.Method+" "+chi.RouteContext(r.Context()).RoutePattern()] {
			next.ServeHTTP(w, r)
			return
		}
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "a bearer token is required")
			return
		}
		id, err := s.tokens.Verify(raw)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "the token is invalid or expired")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), customerKey{}, id)))
	})
}
