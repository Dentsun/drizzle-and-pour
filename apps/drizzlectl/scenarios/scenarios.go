// Package scenarios holds the steps of the live card scenarios: a tip, an incremental authorization, a split shipment, a
// force post, a hold that expires and a refund. Each runs on a funded card through network-sim's control API, pour's day
// close and, for the increment, card-auth's ISO 8583 port, and checks the codes and the balance and holds the customer
// sees on accounts-api. drizzlectl's scenario command and the end-to-end tests run the same steps, as both use closeday.
package scenarios

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	coffeeShop = "SIMCOFFEE000001" // MCC 5814
	coffeeMCC  = "5814"
	// settleWithin bounds one day close: pour retries fetching a file network-sim has not cut without limit.
	settleWithin = 3 * time.Minute
)

// Stack is how the steps reach the services.
type Stack struct {
	HTTP          *http.Client
	NetworkSimURL string
	AccountsURL   string
	CardAuthAddr  string // card-auth's ISO 8583 port, for the incremental authorization
	Pour          closeday.Pour
	Clock         clock.Clock   // DE7 of the incremental authorization
	Poll          time.Duration // the wait between batch reads while pour closes a day
}

// Account is the customer whose balance and holds the steps check, with its session.
type Account struct{ ID, Bearer string }

// Card is the funded card a scenario taps.
type Card struct{ Number, Expiry string }

// Day is one closed business day: what network-sim cut and what pour made of it.
type Day struct {
	closeday.Cut
	Batch *pourv1.Batch
}

// Result is what a scenario leaves for a caller to check or print: the lifecycle it cleared and the days it closed, in
// order. A failed run returns what it got so far with its error.
type Result struct {
	LifecycleID string
	Days        []Day
}

// Scenario is one card scenario: its registry name, the funding its checks assume, and its steps.
type Scenario struct {
	Name    string
	Funding int64 // minor units the account holds, nothing held, before the first step
	Run     func(ctx context.Context, s Stack, a Account, c Card) (Result, error)
}

// All lists the card scenarios in the order `drizzlectl scenario list` prints them.
var All = []Scenario{Tip, Incremental, SplitShipment, ForcePost, HoldExpiry, Refund}

// CloseDay closes the open business date as an operator does: network-sim cuts the file, pour closes that date, and it
// returns once the batch is settled, receivable or blocked. Blocked is returned, not failed, so a caller can assert it.
func (s Stack) CloseDay(ctx context.Context) (Day, error) {
	ctx, cancel := context.WithTimeout(ctx, settleWithin)
	defer cancel()
	cut, err := closeday.CutDay(ctx, s.HTTP, s.NetworkSimURL, "")
	if err != nil {
		return Day{}, err
	}
	batch, err := closeday.Settle(ctx, s.Pour, cut.BusinessDate, s.Poll)
	if err != nil {
		return Day{}, fmt.Errorf("pour closing %s: %w", cut.BusinessDate, err)
	}
	return Day{Cut: cut, Batch: batch}, nil
}

// Closed reports whether pour closed the day: settled (a positive net paid on chain and posted, or a zero net) or
// receivable (a negative net).
func Closed(b *pourv1.Batch) bool {
	return b.GetStatus() == "settled" || b.GetStatus() == "receivable"
}

// closed closes the open day onto r.Days and fails unless pour closed it.
func (s Stack) closed(ctx context.Context, r *Result) error {
	d, err := s.CloseDay(ctx)
	if err != nil {
		return err
	}
	r.Days = append(r.Days, d)
	if !Closed(d.Batch) {
		return fmt.Errorf("%s is %s (block reason %q), want settled or receivable", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetBlockReason())
	}
	return nil
}

// call sends one JSON request (a POST with a fresh Idempotency-Key) and decodes a 2xx reply into out. An error names the
// route and status, never the body, which holds a card number.
func (s Stack) call(ctx context.Context, method, url, bearer string, in, out any) error {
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
	if method == http.MethodPost {
		req.Header.Set("Idempotency-Key", "scenario:"+uuid.NewString())
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var refusal struct{ Error, Reason string }
		_ = json.Unmarshal(raw, &refusal)
		return fmt.Errorf("%s %s: %s%s (HTTP %d)", method, req.URL.Path, refusal.Error, refusal.Reason, resp.StatusCode)
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return fmt.Errorf("%s %s: the reply is not the expected JSON", method, req.URL.Path)
	}
	return nil
}

// tap authorizes amountMinor at the coffee shop through network-sim and fails unless it is approved.
func (s Stack) tap(ctx context.Context, c Card, amountMinor int64) (lifecycleID string, err error) {
	var o struct {
		LifecycleID  string `json:"lifecycle_id"`
		ResponseCode string `json:"response_code"`
	}
	body := map[string]any{"pan": c.Number, "expiry": c.Expiry, "amount_minor": amountMinor, "merchant_id": coffeeShop}
	if err := s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/authorizations", "", body, &o); err != nil {
		return "", err
	}
	if o.ResponseCode != "00" {
		return "", fmt.Errorf("tap of %d answered %q, want 00", amountMinor, o.ResponseCode)
	}
	return o.LifecycleID, nil
}

// capture queues a purchase record for a lifecycle on the open business date. The control route is not capped at the
// authorized amount, so it clears a tip.
func (s Stack) capture(ctx context.Context, lifecycleID string, amountMinor int64, final bool) error {
	return s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/captures", "", map[string]any{"lifecycle_id": lifecycleID, "amount_minor": amountMinor, "final": final}, nil)
}

// wantBalance checks the account's posted and held minor units, and that available is their difference.
func (s Stack) wantBalance(ctx context.Context, a Account, posted, held int64) error {
	var b struct {
		Posted    int64 `json:"posted_minor"`
		Held      int64 `json:"held_minor"`
		Available int64 `json:"available_minor"`
	}
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+a.ID, a.Bearer, nil, &b); err != nil {
		return err
	}
	if b.Posted != posted || b.Held != held || b.Available != posted-held {
		return fmt.Errorf("balance posted %d held %d available %d, want %d, %d, %d", b.Posted, b.Held, b.Available, posted, held, posted-held)
	}
	return nil
}

// Hold is an active hold from the account's activity list.
type Hold struct {
	LifecycleID string `json:"lifecycle_id"`
	HeldMinor   int64  `json:"held_minor"`
}

// wantHolds checks the account's active holds are exactly want, in any order.
func (s Stack) wantHolds(ctx context.Context, a Account, want ...Hold) error {
	var page struct {
		Holds []Hold `json:"holds"`
	}
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+a.ID+"/transactions", a.Bearer, nil, &page); err != nil {
		return err
	}
	left := map[Hold]int{}
	for _, h := range want {
		left[h]++
	}
	for _, h := range page.Holds {
		left[h]--
	}
	for _, n := range left {
		if n != 0 {
			return fmt.Errorf("holds %+v, want %+v", page.Holds, want)
		}
	}
	return nil
}
