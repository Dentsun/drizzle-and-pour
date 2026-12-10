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
	// balanceSummary is accounts-api's one-read answer for the whole customer: Total and Pending cover the main account and
	// every sub-account, Available the main account alone. A page shows these and never adds up rows itself.
	balanceSummary struct {
		Available   int64 `json:"available_minor"`
		Total       int64 `json:"total_minor"`
		Pending     int64 `json:"pending_minor"`
		Subaccounts int   `json:"subaccount_count"`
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
	subaccountCounts struct {
		Total  int `json:"total"`
		Active int `json:"active"`
		Frozen int `json:"frozen"`
	}
	subaccountPage struct {
		Subaccounts []subaccount     `json:"subaccounts"`
		NextCursor  string           `json:"next_cursor"`
		Matched     int              `json:"matched"`
		Counts      subaccountCounts `json:"counts"`
	}
	// subaccountQuery is what accounts-api filters and sorts on: Status "" for all, a name search, and a sort of newest,
	// recent or active. Cursor is where to start: "" for the first row, else a next_cursor from an earlier reply to the
	// same filter, search and sort.
	subaccountQuery struct{ Status, Q, Sort, Cursor string }
	// subaccountList is the rows of a query from its cursor: how many sub-accounts match it, the account's counts by
	// status, and Next, the cursor of the rows after these ("" at the end).
	subaccountList struct {
		Rows    []subaccount
		Matched int
		Counts  subaccountCounts
		Next    string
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
	// apiClient is an API client as accounts-api shows it. Secret is set only in the reply that creates the client.
	apiClient struct {
		ID         string     `json:"id"`
		Name       string     `json:"name"`
		Scopes     []string   `json:"scopes"`
		Status     string     `json:"status"`
		CreatedAt  time.Time  `json:"created_at"`
		LastUsedAt *time.Time `json:"last_used_at"`
		Secret     string     `json:"secret"`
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

// balanceSummary reads Available, Total and Pending for the account from one accounts-api call.
func (c *client) balanceSummary(ctx context.Context, bearer, id string) (balanceSummary, error) {
	var b balanceSummary
	err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(id)+"/balance-summary", bearer, "", nil, &b)
	return b, err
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

// newSubaccount is what the New sub-account form sends. A limit of 0 is left out, so accounts-api's default applies.
type newSubaccount struct {
	Name                    string
	PerTxnMinor, DailyMinor int64
}

// createSubaccount creates a sub-account, and its card, under reference, which accounts-api keys on (it ignores an
// Idempotency-Key): the same reference and body return the stored sub-account. It returns the new sub-account's ID and
// decodes nothing else: the reply of the call that made it holds the card number, which the dashboard never shows or keeps.
func (c *client) createSubaccount(ctx context.Context, bearer, accountID, reference string, in newSubaccount) (string, error) {
	body := struct {
		Name        string `json:"name"`
		Reference   string `json:"reference"`
		PerTxnMinor int64  `json:"per_txn_limit_minor,omitempty"`
		DailyMinor  int64  `json:"daily_limit_minor,omitempty"`
	}{in.Name, reference, in.PerTxnMinor, in.DailyMinor}
	var out struct {
		Subaccount struct {
			ID string `json:"id"`
		} `json:"subaccount"`
	}
	err := c.call(ctx, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/sub-accounts", bearer, "", body, &out)
	return out.Subaccount.ID, err
}

// bankTransfer is bank-sim's record of an inbound transfer; its webhook to accounts-api is what moves the balance.
type bankTransfer struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"` // set on a read only
	Amount    int64  `json:"amount_minor"`
	Status    string `json:"status"` // pending, delivered, or failed when accounts-api refused the webhook for good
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

// createAPIClient creates a client with the sub-accounts scope. The same key and name return the stored client without its
// secret.
func (c *client) createAPIClient(ctx context.Context, bearer, key, name string) (apiClient, error) {
	in := struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}{name, []string{"sub-accounts"}}
	var a apiClient
	err := c.call(ctx, http.MethodPost, "/v1/api-clients", bearer, key, in, &a)
	return a, err
}

// apiClients is the customer's API clients, newest first, revoked ones included.
func (c *client) apiClients(ctx context.Context, bearer string) ([]apiClient, error) {
	var l struct {
		Clients []apiClient `json:"clients"`
	}
	err := c.call(ctx, http.MethodGet, "/v1/api-clients", bearer, "", nil, &l)
	return l.Clients, err
}

func (c *client) revokeAPIClient(ctx context.Context, bearer, id string) error {
	return c.call(ctx, http.MethodDelete, "/v1/api-clients/"+url.PathEscape(id), bearer, "", nil, nil)
}

// bankTransferByID reads one inbound transfer from bank-sim (c is the bank-sim client). It is a read: it can never make
// a transfer.
func (c *client) bankTransferByID(ctx context.Context, id string) (bankTransfer, error) {
	var t bankTransfer
	err := c.call(ctx, http.MethodGet, "/v1/transfers/"+url.PathEscape(id), "", "", nil, &t)
	return t, err
}

// maxSubaccountCallRows is the most rows accounts-api returns in one call to the sub-account list.
const maxSubaccountCallRows = 100

// subaccounts reads want sub-accounts that match qy from qy.Cursor, in qy's order, following next_cursor in calls of at
// most maxSubaccountCallRows. It reads no row past want, so what a page shows sets what it reads.
func (c *client) subaccounts(ctx context.Context, bearer, accountID string, qy subaccountQuery, want int) (subaccountList, error) {
	var out subaccountList
	cursor := qy.Cursor
	for first := true; len(out.Rows) < want; first = false {
		q := url.Values{"limit": {fmt.Sprint(min(want-len(out.Rows), maxSubaccountCallRows))}}
		for k, v := range map[string]string{"status": qy.Status, "q": qy.Q, "sort": qy.Sort, "cursor": cursor} {
			if v != "" {
				q.Set(k, v)
			}
		}
		var p subaccountPage
		if err := c.call(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(accountID)+"/sub-accounts?"+q.Encode(), bearer, "", nil, &p); err != nil {
			return subaccountList{}, err
		}
		if first {
			out.Matched, out.Counts = p.Matched, p.Counts
		}
		out.Rows = append(out.Rows, p.Subaccounts...)
		out.Next = p.NextCursor
		if out.Next == "" {
			break
		}
		cursor = out.Next
	}
	return out, nil
}

// movableSubaccounts is the sub-accounts the Move money form offers: active ones, then frozen ones while there is room,
// at most maxSubaccountCallRows in all. accounts-api refuses a pending, closing or closed one.
// shortcut: the form offers the first 100 active then frozen and is read on every poll (up to 100 ledger balance reads),
// though only the first render's options are used; add a name search to the form and read the list only when it is drawn.
func (c *client) movableSubaccounts(ctx context.Context, bearer, accountID string) ([]subaccount, error) {
	var out []subaccount
	for _, status := range []string{"active", "frozen"} {
		l, err := c.subaccounts(ctx, bearer, accountID, subaccountQuery{Status: status}, maxSubaccountCallRows-len(out))
		if err != nil {
			return nil, err
		}
		out = append(out, l.Rows...)
		if len(out) == maxSubaccountCallRows {
			break
		}
	}
	return out, nil
}

// activityPageSize is the most postings accounts-api returns in one page.
const activityPageSize = 200

// activityQuery is what one activity read asks for: a page size, where the page starts ("" for the newest) and the first
// business date (YYYY-MM-DD, "" for no lower bound) it covers.
type activityQuery struct {
	Limit        int
	Cursor, From string
}

// activity reads one page of postings, newest first, and the active holds when the page is the first. The page's own
// next_cursor says whether older postings exist.
func (c *client) activity(ctx context.Context, bearer, accountID string, qy activityQuery) (activity, error) {
	return c.activityAt(ctx, bearer, "/v1/accounts/"+url.PathEscape(accountID), qy)
}

// subaccountActivity is activity for one sub-account: its holds on the first page, and its postings.
func (c *client) subaccountActivity(ctx context.Context, bearer, id string, qy activityQuery) (activity, error) {
	return c.activityAt(ctx, bearer, "/v1/sub-accounts/"+url.PathEscape(id), qy)
}

// subaccount reads one sub-account. accounts-api answers a sub-account that is not the customer's with the same 404 as an
// unknown one.
func (c *client) subaccount(ctx context.Context, bearer, id string) (subaccount, error) {
	var a subaccount
	err := c.call(ctx, http.MethodGet, "/v1/sub-accounts/"+url.PathEscape(id), bearer, "", nil, &a)
	return a, err
}

// activityAt reads the transactions of base, an account or a sub-account.
func (c *client) activityAt(ctx context.Context, bearer, base string, qy activityQuery) (activity, error) {
	q := url.Values{"limit": {fmt.Sprint(qy.Limit)}}
	for k, v := range map[string]string{"cursor": qy.Cursor, "from": qy.From} {
		if v != "" {
			q.Set(k, v)
		}
	}
	var a activity
	err := c.call(ctx, http.MethodGet, base+"/transactions?"+q.Encode(), bearer, "", nil, &a)
	return a, err
}
