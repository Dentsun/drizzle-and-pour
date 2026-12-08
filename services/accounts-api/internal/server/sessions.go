package server

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/auth"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// CreateSession logs a customer in. An unknown email and a wrong password get the same 401, after the same hashing work.
// Both limits run before any hashing; the per-email one counts an address whether or not it has an account, so a 429
// says nothing about the email either.
func (s *Server) CreateSession(w http.ResponseWriter, r *http.Request) {
	if limited(w, s.logIns, ratelimit.ClientIP(r, s.trusted)) {
		return
	}
	var body api.Credentials
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	email, valid := normalizeEmail(body.Email)
	if valid && limited(w, s.logInEmails, email) {
		return
	}
	if len(body.Password) > maxPasswordLen { // no account has such a password, so this says nothing about the email
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "email or password is wrong")
		return
	}
	ctx := r.Context()
	err := pgx.ErrNoRows // an address that cannot be registered is an unknown one
	var customer db.GetCustomerByEmailRow
	if valid {
		customer, err = db.New(s.pool).GetCustomerByEmail(ctx, email)
	}
	var customerID uuid.UUID
	matched := false
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = s.hasher.VerifyUnknown(ctx, body.Password)
	case err == nil:
		customerID = customer.ID
		matched, err = s.hasher.Verify(ctx, body.Password, customer.PasswordHash)
	}
	if err != nil {
		internalFailure("login", err).write(w)
		return
	}
	if !matched {
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "email or password is wrong")
		return
	}
	signed, err := s.tokens.Issue(customerID)
	if err != nil {
		internalFailure("issue token", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, api.Session{AccessToken: signed, TokenType: "Bearer", ExpiresIn: int(auth.TokenTTL.Seconds())})
}
