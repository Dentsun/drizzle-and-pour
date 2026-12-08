package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const maxReply = 1 << 20

// apiError is a refusal from accounts-api ({"reason","message"}) or bank-sim, which names no reason the pages read.
type apiError struct {
	from   string
	status int
	reason string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: %s (HTTP %d)", e.from, e.reason, e.status)
}

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == status
}

func reasonOf(err error) string {
	var e *apiError
	if errors.As(err, &e) {
		return e.reason
	}
	return ""
}

// The JSON the pages read. They are local structs: an app never imports a service's generated code.
type (
	session struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	me struct {
		AccountIDs  []string `json:"account_ids"`
		Email       string   `json:"email"`
		DisplayName string   `json:"display_name"`
	}
	balance struct {
		Posted    int64 `json:"posted_minor"`
		Held      int64 `json:"held_minor"`
		Available int64 `json:"available_minor"`
	}
	account struct {
		ID       string `json:"id"`
		Currency string `json:"currency"`
		Mode     string `json:"mode"`
		balance
	}
	// cardSummary is a sub-account's open card as accounts-api shows it: the last four digits and the status, never the number.
	cardSummary struct {
		Last4  string `json:"last4"`
		Status string `json:"status"`
	}
	subaccount struct {
		ID             string       `json:"id"`
		Name           string       `json:"name"`
		Status         string       `json:"status"`
		Balance        *balance     `json:"balance"`
		Card           *cardSummary `json:"card"`
		LastUsedAt     *time.Time   `json:"last_used_at"`
		Transactions7d int64        `json:"transactions_7d"`
	}
	subaccountPage struct {
		Subaccounts []subaccount `json:"subaccounts"`
		NextCursor  string       `json:"next_cursor"`
	}
	hold struct {
		LifecycleID  string    `json:"lifecycle_id"`
		Held         int64     `json:"held_minor"`
		ExpiresAt    time.Time `json:"expires_at"`
		CreatedAt    time.Time `json:"created_at"`
		MerchantName string    `json:"merchant_name"`
	}
	posting struct {
		ID           string    `json:"id"`
		Type         string    `json:"type"`
		BusinessDate string    `json:"business_date"`
		Amount       int64     `json:"amount_minor"`
		CreatedAt    time.Time `json:"created_at"`
		MerchantName string    `json:"merchant_name"`
		SubaccountID string    `json:"subaccount_id"`
	}
	activity struct {
		Holds        []hold    `json:"holds"`
		Transactions []posting `json:"transactions"`
		NextCursor   string    `json:"next_cursor"`
	}
)

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// signUpRequest is the sign-up body. It is not credentials: accounts-api refuses unknown fields on log-in.
type signUpRequest struct {
	credentials
	DisplayName string `json:"display_name,omitempty"`
}

// client is one REST dependency: accounts-api, or bank-sim for Add funds. name says which in errors.
type client struct {
	name string
	base string
	http *http.Client
}

// call sends one JSON request and decodes a 2xx reply into out. An error never repeats the request body, which holds a
// password on sign-up and log-in.
func (c *client) call(ctx context.Context, method, path, bearer, idemKey string, in, out any) error {
	return c.callFor(ctx, "", method, path, bearer, idemKey, in, out)
}

// callFor is call on behalf of a browser: forwardedFor (ratelimit.ForwardedFor of its request) names it to accounts-api,
// which limits sign-up and log-in per client address (ADR 0104).
func (c *client) callFor(ctx context.Context, forwardedFor, method, path, bearer, idemKey string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body) //nolint:gosec // G704: base is the operator-set accounts-api URL and ids in path are escaped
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
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	resp, err := c.http.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var refusal struct{ Reason string }
		_ = json.Unmarshal(raw, &refusal)
		return &apiError{from: c.name, status: resp.StatusCode, reason: refusal.Reason}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: the reply is not the expected JSON", method, req.URL.Path)
	}
	return nil
}

func (c *client) signUp(ctx context.Context, forwardedFor string, in signUpRequest, idemKey string) error {
	return c.callFor(ctx, forwardedFor, http.MethodPost, "/v1/customers", "", idemKey, in, nil)
}

func (c *client) logIn(ctx context.Context, forwardedFor string, cr credentials) (session, error) {
	var s session
	err := c.callFor(ctx, forwardedFor, http.MethodPost, "/v1/sessions", "", "", cr, &s)
	return s, err
}

// me is who the session speaks for: the customer's accounts and email.
func (c *client) me(ctx context.Context, bearer string) (me, error) {
	var m me
	err := c.call(ctx, http.MethodGet, "/v1/me", bearer, "", nil, &m)
	return m, err
}

// name is what the top bar calls the customer: the display name given at sign-up, else the email.
func (m me) name() string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.Email
}

// accountID is the customer's account. A customer has one USD account in v1.
func (m me) accountID() (string, error) {
	if len(m.AccountIDs) == 0 {
		return "", errors.New("accounts-api: the customer has no account")
	}
	return m.AccountIDs[0], nil
}

func (c *client) account(ctx context.Context, bearer, id string) (account, error) {
	var a account
	err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(id), bearer, "", nil, &a)
	return a, err
}

// setMode sets the account mode, usd or usdc_visible.
func (c *client) setMode(ctx context.Context, bearer, id, mode string) error {
	return c.call(ctx, http.MethodPatch, "/v1/accounts/"+url.PathEscape(id), bearer, "", map[string]string{"mode": mode}, nil)
}

// depositAddress is the account's deposit address; accounts-api answers it in usdc_visible mode only.
func (c *client) depositAddress(ctx context.Context, bearer, id string) (string, error) {
	var a struct {
		Address string `json:"address"`
	}
	err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(id)+"/deposit-address", bearer, "", nil, &a)
	return a.Address, err
}

// moveMoney posts an allocation (route "allocations") or a return (route "returns") for the sub-account. The same key and
// body return the stored movement and move nothing.
func (c *client) moveMoney(ctx context.Context, bearer, key, subaccountID, route string, cents int64) error {
	in := struct {
		Amount int64 `json:"amount_minor"`
	}{cents}
	return c.call(ctx, http.MethodPost, "/v1/sub-accounts/"+url.PathEscape(subaccountID)+"/"+route, bearer, key, in, nil)
}

// bankTransfer is bank-sim's record of an inbound transfer; its webhook to accounts-api is what moves the balance.
type bankTransfer struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// sendBankTransfer asks bank-sim (c is the bank-sim client) for an inbound transfer to the account. The same key and
// body return the same transfer.
func (c *client) sendBankTransfer(ctx context.Context, key, accountID string, cents int64) (bankTransfer, error) {
	in := struct {
		AccountID string `json:"account_id"`
		Amount    int64  `json:"amount_minor"`
	}{accountID, cents}
	var t bankTransfer
	err := c.call(ctx, http.MethodPost, "/v1/transfers", "", key, in, &t)
	return t, err
}

// maxSubaccountPages bounds one page view; more sub-accounts than this many pages hold are cut off and the page says so.
// shortcut: no paging in the UI and one ledger read per sub-account behind each call, so a customer with hundreds of sub-accounts
// shows the newest ones only. Add paging when the sub-accounts page is built for real.
const (
	subaccountPageSize = 50
	maxSubaccountPages = 4
)

// subaccounts lists the account's sub-accounts, newest first, following next_cursor up to maxSubaccountPages pages. more is true when
// it stopped with pages left.
func (c *client) subaccounts(ctx context.Context, bearer, accountID string) (all []subaccount, more bool, err error) {
	cursor := ""
	for range maxSubaccountPages {
		q := url.Values{"limit": {fmt.Sprint(subaccountPageSize)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var p subaccountPage
		if err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/sub-accounts?"+q.Encode(), bearer, "", nil, &p); err != nil {
			return nil, false, err
		}
		all = append(all, p.Subaccounts...)
		if p.NextCursor == "" {
			return all, false, nil
		}
		cursor = p.NextCursor
	}
	return all, true, nil
}

// activityPageSize is the most postings accounts-api returns in one page.
const activityPageSize = 200

// activity reads holds (first page only) and postings, newest first, following next_cursor until a page reaches back
// past since or maxPages pages are read. more is true when it stopped with postings at or after since possibly left
// unread.
func (c *client) activity(ctx context.Context, bearer, accountID string, since time.Time, maxPages int) (a activity, more bool, err error) {
	cursor := ""
	for range maxPages {
		q := url.Values{"limit": {fmt.Sprint(activityPageSize)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var p activity
		if err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/transactions?"+q.Encode(), bearer, "", nil, &p); err != nil {
			return activity{}, false, err
		}
		if cursor == "" {
			a.Holds = p.Holds
		}
		a.Transactions = append(a.Transactions, p.Transactions...)
		n := len(p.Transactions)
		if p.NextCursor == "" || n == 0 || p.Transactions[n-1].CreatedAt.Before(since) {
			return a, false, nil
		}
		cursor = p.NextCursor
	}
	return a, true, nil
}
