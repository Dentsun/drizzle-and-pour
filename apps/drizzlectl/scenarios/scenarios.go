// Package scenarios holds the steps of the live scenarios drizzlectl plays itself. The card scenarios (a tip, an
// incremental authorization, a split shipment, a force post, a hold that expires and a refund) run on a funded card
// through network-sim's control API, pour's day close and, for the increment, card-auth's ISO 8583 port. The money and API
// scenarios (a bank transfer sent twice, a day close paid on chain, an API client, sub-accounts, an agent's rules and an
// outside merchant) drive bank-sim, accounts-api's client and sub-account routes and network-sim's acquirer API the way
// a bank, an integrator and a shop do. Each checks the codes and the balances and holds the customer sees on
// accounts-api. drizzlectl's scenario command and the end-to-end tests run the same steps, as both use closeday.
package scenarios

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/jsonapi"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	// CoffeeShop is the simulator's default merchant (MCC 5814), where the scenarios tap.
	CoffeeShop = "SIMCOFFEE000001"
	coffeeMCC  = "5814"
	// terminalID and terminalName identify drizzlectl's scenario terminal on the incremental 0100 (DE41, DE43).
	terminalID   = "SCEN0001"
	terminalName = "drizzlectl scenario"
	// SettleWithin bounds one day close: pour retries fetching a file network-sim has not cut without limit.
	SettleWithin = 3 * time.Minute
	// MaxProbes bounds a wait for policy to answer a card as expected: policy hears of cards and rule changes through
	// Kafka, and nothing says it has caught up. At drizzlectl's 250ms poll it is a minute.
	MaxProbes = 240
)

// Stack is how the steps reach the services.
type Stack struct {
	HTTP          *http.Client
	NetworkSimURL string
	AccountsURL   string
	BankSimURL    string
	CardAuthAddr  string // card-auth's ISO 8583 port, for the incremental authorization
	MerchantKey   string // the outside shop's acquirer API key, for the scenarios that set NeedsMerchantKey
	Pour          closeday.Pour
	Clock         clock.Clock   // DE7 of the incremental authorization and the expiries the steps set
	Poll          time.Duration // the wait between taps while policy catches up, and between reads while a step waits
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

// Scenario is one scenario: its registry name, the funding its checks assume, what else it needs, and its steps.
type Scenario struct {
	Name    string
	Funding int64 // minor units the account holds, nothing held, before the first step; zero is an account never funded
	// NoCard is set when the steps need no card on the main account: they issue sub-account cards or none, so a caller
	// neither issues nor probes one, and the steps get a zero Card.
	NoCard bool
	// NeedsMerchantKey is set when the steps charge through the acquirer API, so a caller without the shop's key can
	// refuse before any request.
	NeedsMerchantKey bool
	Run              func(ctx context.Context, s Stack, a Account, c Card) (Result, error)
}

// All lists the scenarios in the order `drizzlectl scenario list` prints them.
var All = []Scenario{Tip, Incremental, SplitShipment, ForcePost, HoldExpiry, Refund,
	BankTransferTwice, DayClose, APIClient, SubAccounts, AgentRules, OutsideMerchant}

// CloseDay closes the open business date as an operator does: network-sim cuts the file, pour closes that date, and it
// returns once the batch is settled, receivable or blocked. Blocked is returned, not failed, so a caller can assert it.
func (s Stack) CloseDay(ctx context.Context) (Day, error) {
	ctx, cancel := context.WithTimeout(ctx, SettleWithin)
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

// call is jsonapi.Call with a fresh Idempotency-Key on every POST.
func (s Stack) call(ctx context.Context, method, url, bearer string, in, out any) error {
	return jsonapi.Call(ctx, s.HTTP, method, url, bearer, freshKey(method), in, out)
}

// callWant is call that also wants one 2xx status: 201 for a new resource, 202 for work started, 200 for the rest.
func (s Stack) callWant(ctx context.Context, want int, method, url, bearer string, in, out any) error {
	return s.callKeyed(ctx, want, method, url, bearer, freshKey(method), in, out)
}

// callKeyed is callWant under the caller's Idempotency-Key; empty sends none.
func (s Stack) callKeyed(ctx context.Context, want int, method, url, bearer, key string, in, out any) error {
	got, err := jsonapi.CallStatus(ctx, s.HTTP, method, url, bearer, key, in, out)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s %s answered HTTP %d, want %d", method, url, got, want)
	}
	return nil
}

func freshKey(method string) string {
	if method != http.MethodPost {
		return ""
	}
	return "scenario:" + uuid.NewString()
}

// tap authorizes amountMinor at the coffee shop through network-sim and fails unless it is approved.
func (s Stack) tap(ctx context.Context, c Card, amountMinor int64) (lifecycleID string, err error) {
	return s.tapAt(ctx, c, amountMinor, CoffeeShop, "00")
}

// tapAt authorizes amountMinor at a merchant through network-sim and fails unless it is answered want.
func (s Stack) tapAt(ctx context.Context, c Card, amountMinor int64, merchant, want string) (lifecycleID string, err error) {
	o, err := s.authorize(ctx, c, amountMinor, merchant)
	if err != nil {
		return "", err
	}
	if o.ResponseCode != want {
		return "", fmt.Errorf("tap of %d at %s answered %q, want %s", amountMinor, merchant, o.ResponseCode, want)
	}
	return o.LifecycleID, nil
}

type outcome struct {
	LifecycleID  string `json:"lifecycle_id"`
	ResponseCode string `json:"response_code"`
}

// authorize sends one 0100 through network-sim on a fresh key, so every tap is a new purchase.
func (s Stack) authorize(ctx context.Context, c Card, amountMinor int64, merchant string) (outcome, error) {
	var o outcome
	body := map[string]any{"pan": c.Number, "expiry": c.Expiry, "amount_minor": amountMinor, "merchant_id": merchant}
	err := s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/authorizations", "", body, &o)
	return o, err
}

// Probe taps a card until the issuer answers want, at most MaxProbes times. A probe is over a limit, off a list or on an
// unfunded card, so one that arrives before policy has caught up is declined and never approved.
func (s Stack) Probe(ctx context.Context, c Card, amountMinor int64, merchant, want string) error {
	last := ""
	for range MaxProbes {
		o, err := s.authorize(ctx, c, amountMinor, merchant)
		if err != nil {
			return err
		}
		if last = o.ResponseCode; last == want {
			return nil
		}
		if err := s.pause(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("policy did not answer %s for the card after %d taps (last answer %q): the events may not be flowing", want, MaxProbes, last)
}

func (s Stack) pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.Poll):
		return nil
	}
}

// await reads until done says so, for at most within.
func (s Stack) await(ctx context.Context, what string, within time.Duration, done func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		ok, err := done(ctx)
		if err != nil || ok {
			return err
		}
		if err := s.pause(ctx); err != nil {
			return fmt.Errorf("%s: not within %s", what, within)
		}
	}
}

// useInterchange sets network-sim's interchange mode and returns a func that puts back the mode it found. The mode is
// process state in network-sim, so the put-back runs even when ctx has ended.
func (s Stack) useInterchange(ctx context.Context, mode string) (putBack func() error, err error) {
	var was struct {
		Mode string `json:"mode"`
	}
	if err := s.call(ctx, http.MethodGet, s.NetworkSimURL+"/v1/interchange", "", nil, &was); err != nil {
		return nil, err
	}
	if err := s.setInterchange(ctx, mode); err != nil {
		return nil, err
	}
	return func() error {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return s.setInterchange(back, was.Mode)
	}, nil
}

func (s Stack) setInterchange(ctx context.Context, mode string) error {
	return s.call(ctx, http.MethodPut, s.NetworkSimURL+"/v1/interchange", "", map[string]string{"mode": mode}, nil)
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
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID), a.Bearer, nil, &b); err != nil {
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
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID)+"/transactions", a.Bearer, nil, &page); err != nil {
		return err
	}
	if !sameHolds(page.Holds, want) {
		return fmt.Errorf("holds %+v, want %+v", page.Holds, want)
	}
	return nil
}

// sameHolds reports whether two hold lists hold the same holds, in any order.
func sameHolds(got, want []Hold) bool {
	left := map[Hold]int{}
	for _, h := range want {
		left[h]++
	}
	for _, h := range got {
		left[h]--
	}
	for _, n := range left {
		if n != 0 {
			return false
		}
	}
	return true
}
