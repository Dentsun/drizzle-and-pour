package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	cardscen "github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/scenarios"
)

const casinoMerchant = "SIMCASINO000001" // MCC 7995

const (
	kindCLI  = "cli"  // runs with `drizzlectl scenario NAME`
	kindMake = "make" // needs a signing key, a chain transfer, a process kill or a trace query: runs with a make target
)

// scenarioDef is one scenario: how it runs and, for the CLI ones, the money its account needs.
type scenarioDef struct {
	Name, Kind string
	Target     string // the make target, for kindMake
	Funding    int64  // minor units credited to the account, for kindCLI; zero credits nothing
	// Steps, when set, are played here (apps/drizzlectl/scenarios); otherwise network-sim plays the scenario by name.
	Steps func(context.Context, cardscen.Stack, cardscen.Account, cardscen.Card) (cardscen.Result, error)
	// NoCard and NeedsMerchantKey are the played scenario's: no card on the main account, and the outside shop's key.
	NoCard, NeedsMerchantKey bool
}

// scenarios is the one list of scenarios, in the order `scenario list` prints them. A scenario is named here once.
// network-sim's are funded with 100.00, except the race, which has funds for one tap; the played ones name their own.
var scenarios = slices.Concat([]scenarioDef{
	{Name: "approved-tap", Kind: kindCLI, Funding: 10000},
	{Name: "decline-matrix", Kind: kindCLI, Funding: 10000},
	{Name: "duplicate-request", Kind: kindCLI, Funding: 10000},
	{Name: "race-last-funds", Kind: kindCLI, Funding: 500},
	{Name: "reversal", Kind: kindCLI, Funding: 10000},
}, playedHere(), []scenarioDef{
	{Name: "fund-from-wallet", Kind: kindMake, Target: "test-e2e"},
	{Name: "ramp-shortfall", Kind: kindMake, Target: "test-e2e"},
	{Name: "recon-clean-and-faults", Kind: kindMake, Target: "test-e2e"},
	{Name: "one-trace", Kind: kindMake, Target: "test-e2e"},
	{Name: "crash-safety", Kind: kindMake, Target: "test-chaos"},
})

func playedHere() []scenarioDef {
	out := make([]scenarioDef, len(cardscen.All))
	for i, s := range cardscen.All {
		out[i] = scenarioDef{Name: s.Name, Kind: kindCLI, Funding: s.Funding, Steps: s.Run, NoCard: s.NoCard, NeedsMerchantKey: s.NeedsMerchantKey}
	}
	return out
}

func (a *app) listScenarios() {
	for _, s := range scenarios {
		if s.Kind == kindMake {
			a.printf("%s %s %s\n", s.Name, s.Kind, s.Target)
		} else {
			a.printf("%s %s\n", s.Name, s.Kind)
		}
	}
}

type step struct {
	Name         string `json:"name"`
	ExpectedCode string `json:"expected_code"`
	outcome
}

// customer is a throwaway customer a scenario runs on. Its session lives in memory only.
type customer struct {
	a               *app
	account, bearer string
}

func (a *app) scenario(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError{"scenario: want exactly one scenario name, or list"}
	}
	name := args[0]
	if name == "list" {
		a.listScenarios()
		return nil
	}
	i := slices.IndexFunc(scenarios, func(s scenarioDef) bool { return s.Name == name })
	if i < 0 {
		names := make([]string, len(scenarios))
		for j, s := range scenarios {
			names[j] = s.Name
		}
		return usageError{fmt.Sprintf("scenario: unknown scenario %q; the scenarios are %s (see `scenario list`)", name, strings.Join(names, ", "))}
	}
	def := scenarios[i]
	if def.Kind == kindMake {
		return usageError{fmt.Sprintf("scenario: %s is not a command; it runs with `make %s`", name, def.Target)}
	}
	var merchantKey string
	if def.NeedsMerchantKey {
		key, err := cardscen.OutsideShopKey(a.Getenv(cardscen.MerchantKeysEnv))
		if err != nil {
			return fmt.Errorf("scenario %s charges through the acquirer API: %w", name, err)
		}
		merchantKey = key
	}
	var pour closeday.Pour
	if def.Steps != nil {
		p, closePour, err := a.dialPour(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = closePour() }()
		pour = p
	}
	c, err := a.newCustomer(ctx)
	if err != nil {
		return err
	}
	a.printf("account_id %s\n", c.account)
	var one card
	var params map[string]any
	if !def.NoCard {
		if one, params, err = c.prepare(ctx, name, def.Funding); err != nil {
			return err
		}
	}
	if def.Funding > 0 {
		if err := a.credit(ctx, "scenario:"+uuid.NewString(), c.account, def.Funding, "scenario setup", a.Operator); err != nil {
			return err
		}
	}
	if def.Steps != nil {
		return a.play(ctx, def, pour, merchantKey, c, one)
	}
	var played struct {
		Steps []step `json:"steps"`
	}
	if err := a.call(ctx, "POST", a.simURL+"/v1/scenarios/"+name, "", uuid.NewString(), params, &played); err != nil {
		return err
	}
	for _, s := range played.Steps {
		a.printf("step %s code %s expected %s approval %s lifecycle %s timed_out %v\n", s.Name, s.ResponseCode, s.ExpectedCode, s.ApprovalCode, s.LifecycleID, s.TimedOut)
	}
	if name == "race-last-funds" {
		counts := raceCodes(played.Steps)
		a.printf("race %d approved, %d declined 51, %d answered 91\n", counts["00"], counts["51"], counts["91"])
	}
	wrong := checkSteps(name, played.Steps)
	if err := a.printStatus(ctx, c.bearer, c.account); err != nil {
		return err
	}
	if len(wrong) > 0 {
		return errors.New("scenario " + name + ": " + strings.Join(wrong, "; "))
	}
	return nil
}

// play runs a scenario's steps here, then prints the lifecycle, each day it closed and the account's status. The steps
// check their own codes and balances; the first miss ends the run with its error.
func (a *app) play(ctx context.Context, def scenarioDef, pour closeday.Pour, merchantKey string, c *customer, one card) error {
	st := cardscen.Stack{HTTP: a.HTTP, NetworkSimURL: a.simURL, AccountsURL: a.accountsURL, BankSimURL: a.bankSimURL, CardAuthAddr: a.cardAuthTarget,
		MerchantKey: merchantKey, Pour: pour, Clock: a.Clock, Poll: a.Poll}
	res, err := def.Steps(ctx, st, cardscen.Account{ID: c.account, Bearer: c.bearer}, cardscen.Card{Number: one.Number, Expiry: one.Expiry})
	if res.LifecycleID != "" {
		a.printf("lifecycle_id %s\n", res.LifecycleID)
	}
	for _, d := range res.Days {
		a.printf("business_date %s status %s records %d net %d\n", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetRecordCount(), d.Batch.GetNetMinor())
	}
	statusErr := a.printStatus(ctx, c.bearer, c.account)
	if err != nil {
		return errors.Join(fmt.Errorf("scenario %s: %w", def.Name, err), statusErr)
	}
	return statusErr
}

// checkSteps lists what a played scenario got wrong. Most steps carry an expected code. The race and the duplicate
// carry none, so each has a rule over its steps as a whole: at most one approval in the race (INV-4), every other tap
// 51 or 91 (at card-auth's 80 ms deadline the tail of the card's line runs out of time, ADR 0119 and 0132), and
// identical replies to the repeated request (INV-5).
func checkSteps(name string, steps []step) []string {
	if len(steps) == 0 {
		return []string{"the scenario returned no steps"}
	}
	var wrong []string
	for _, s := range steps {
		if s.ExpectedCode != "" && s.ResponseCode != s.ExpectedCode {
			wrong = append(wrong, fmt.Sprintf("%s answered %q, expected %q", s.Name, s.ResponseCode, s.ExpectedCode))
		}
	}
	switch name {
	case "race-last-funds":
		counts := raceCodes(steps)
		if counts["00"] > 1 {
			wrong = append(wrong, fmt.Sprintf("%d taps gave %d approvals, want at most one", len(steps), counts["00"]))
		}
		for _, s := range steps {
			if c := s.ResponseCode; c != "00" && c != "51" && c != "91" {
				wrong = append(wrong, fmt.Sprintf("%s answered %q, want 00, 51 or 91", s.Name, c))
			}
		}
	case "duplicate-request":
		for _, s := range steps {
			if s.ResponseCode != "00" || s.ApprovalCode == "" || s.ApprovalCode != steps[0].ApprovalCode || s.LifecycleID != steps[0].LifecycleID {
				wrong = append(wrong, fmt.Sprintf("%s differs from the first reply, want code 00 with the same approval code and lifecycle", s.Name))
			}
		}
	}
	return wrong
}

// raceCodes counts the race's taps by response code.
func raceCodes(steps []step) map[string]int {
	counts := map[string]int{}
	for _, s := range steps {
		counts[s.ResponseCode]++
	}
	return counts
}

// newCustomer signs a customer up and logs in. The credentials are random and never shown.
func (a *app) newCustomer(ctx context.Context) (*customer, error) {
	pw := make([]byte, 16)
	if _, err := rand.Read(pw); err != nil {
		return nil, err
	}
	creds := credentials{Email: uuid.NewString() + "@example.test", Password: hex.EncodeToString(pw)}
	var out struct {
		AccountID string `json:"account_id"`
	}
	if err := a.call(ctx, "POST", a.accountsURL+"/v1/customers", "", uuid.NewString(), creds, &out); err != nil {
		return nil, err
	}
	bearer, err := a.openSession(ctx, creds)
	if err != nil {
		return nil, err
	}
	return &customer{a: a, account: out.AccountID, bearer: bearer}, nil
}

func (c *customer) patchCard(ctx context.Context, id string, patch map[string]any) error {
	return c.a.call(ctx, "PATCH", c.a.accountsURL+"/v1/cards/"+url.PathEscape(id), c.bearer, "", patch, nil)
}

func asParam(c card) map[string]string { return map[string]string{"pan": c.Number, "expiry": c.Expiry} }

// prepare issues the cards a scenario needs and waits until policy knows each one's state. The waits tap the card
// unfunded, so no hold can result. funding is what the scenario will credit to the account. It returns the card of a
// one-card scenario and network-sim's parameters.
func (c *customer) prepare(ctx context.Context, name string, funding int64) (card, map[string]any, error) {
	if name != "decline-matrix" {
		one, err := c.a.issueCard(ctx, c.bearer, c.account)
		if err != nil {
			return card{}, nil, err
		}
		params := map[string]any{"card": asParam(one)}
		if name == "race-last-funds" {
			params["amount_minor"] = funding // every tap asks for all the funds
		}
		return one, params, c.a.probe(ctx, one, 450, defaultMerchant, "51")
	}
	cards := make([]card, 4)
	for i := range cards {
		var err error
		if cards[i], err = c.a.issueCard(ctx, c.bearer, c.account); err != nil {
			return card{}, nil, err
		}
	}
	plain, frozen, blocked, daily := cards[0], cards[1], cards[2], cards[3]
	for _, p := range []struct {
		c     card
		patch map[string]any
	}{
		{frozen, map[string]any{"status": "frozen"}},
		{blocked, map[string]any{"blocked_mccs": []string{"7995"}}},
		{daily, map[string]any{"daily_limit_minor": 5000}},
	} {
		if err := c.patchCard(ctx, p.c.ID, p.patch); err != nil {
			return card{}, nil, err
		}
	}
	for _, p := range []struct {
		c        card
		amount   int64
		merchant string
		want     string
	}{
		{plain, 450, defaultMerchant, "51"}, {frozen, 450, defaultMerchant, "62"},
		{blocked, 450, casinoMerchant, "57"}, {daily, 5001, defaultMerchant, "61"},
	} {
		if err := c.a.probe(ctx, p.c, p.amount, p.merchant, p.want); err != nil {
			return card{}, nil, err
		}
	}
	return card{}, map[string]any{
		"plain": asParam(plain), "frozen": asParam(frozen), "blocked_category": asParam(blocked), "daily_limit": asParam(daily),
		"available_minor": funding, "daily_limit_minor": 5000,
	}, nil
}

// probe taps an unfunded card until the issuer answers want.
func (a *app) probe(ctx context.Context, c card, amountMinor int64, merchant, want string) error {
	st := cardscen.Stack{HTTP: a.HTTP, NetworkSimURL: a.simURL, Poll: a.Poll}
	return st.Probe(ctx, cardscen.Card{Number: c.Number, Expiry: c.Expiry}, amountMinor, merchant, want)
}
