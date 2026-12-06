package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

// The scripted merchants of the first migration.
const (
	coffeeShop = "SIMCOFFEE000001" // MCC 5814
	casino     = "SIMCASINO000001" // MCC 7995
)

// Card is a card number and its expiry, prepared by the caller. The simulator never calls Drizzle to make one.
type Card struct {
	PAN    string `json:"pan"`
	Expiry string `json:"expiry"`
}

// Step is one message of a scenario and what came back.
type Step struct {
	Name string `json:"name"`
	// ExpectedCode is what the scenario's script says the issuer should answer, when it says.
	ExpectedCode string `json:"expected_code,omitempty"`
	Outcome
}

// ScenarioResult lists a scenario's steps in the order they ran, or for a race the order they were started.
type ScenarioResult struct {
	Scenario string `json:"scenario"`
	Steps    []Step `json:"steps"`
}

// RunScenario plays a named scenario against the issuer. params is a JSON object, documented on each parameter type.
func (s *Sim) RunScenario(ctx context.Context, name string, params json.RawMessage) (ScenarioResult, error) {
	var (
		steps []Step
		err   error
	)
	switch name {
	case "approved-tap":
		steps, err = s.approvedTap(ctx, params)
	case "decline-matrix":
		steps, err = s.declineMatrix(ctx, params)
	case "duplicate-request":
		steps, err = s.duplicateRequest(ctx, params)
	case "race-last-funds":
		steps, err = s.raceLastFunds(ctx, params)
	case "reversal":
		steps, err = s.reversalScenario(ctx, params)
	default:
		return ScenarioResult{}, fmt.Errorf("%w: scenario %q", ErrNotFound, name)
	}
	return ScenarioResult{Scenario: name, Steps: steps}, err
}

// decode reads a scenario's parameters strictly and rejects a trailing second value.
func decode(params json.RawMessage, into any) error {
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%w: scenario parameters: %v", ErrInvalid, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: scenario parameters: trailing data", ErrInvalid)
	}
	return nil
}

func orDefault(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}

func (c Card) request(amount int64, merchant string) AuthRequest {
	return AuthRequest{PAN: c.PAN, Expiry: c.Expiry, AmountMinor: amount, MerchantID: merchant}
}

func step(name, expected string, o Outcome) Step {
	return Step{Name: name, ExpectedCode: expected, Outcome: o}
}

// ApprovedTapParams: A $4.50 purchase at a coffee shop. AmountMinor defaults to 450.
type ApprovedTapParams struct {
	Card        Card  `json:"card"`
	AmountMinor int64 `json:"amount_minor"`
}

func (s *Sim) approvedTap(ctx context.Context, params json.RawMessage) ([]Step, error) {
	var p ApprovedTapParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	o, err := s.Authorize(ctx, p.Card.request(orDefault(p.AmountMinor, 450), coffeeShop))
	return []Step{step("tap", "00", o)}, err
}

// DeclineMatrixParams: seven taps, each meant to trip exactly one rule, in the order 14, 54, 62, 57, 61, 51, 12.
// Plain is an active card with AvailableMinor in its account; the unknown card is made up. Frozen is a frozen card,
// Blocked has category 7995 blocked, and Daily has a daily limit of DailyLimitMinor. The 61 tap asks for
// DailyLimitMinor+1 and the 51 tap for AvailableMinor+1, so both must stay under the per-transaction limit.
type DeclineMatrixParams struct {
	Plain           Card  `json:"plain"`
	Frozen          Card  `json:"frozen"`
	Blocked         Card  `json:"blocked_category"`
	Daily           Card  `json:"daily_limit"`
	AvailableMinor  int64 `json:"available_minor"`
	DailyLimitMinor int64 `json:"daily_limit_minor"`
}

func (s *Sim) declineMatrix(ctx context.Context, params json.RawMessage) ([]Step, error) {
	var p DeclineMatrixParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if p.AvailableMinor <= 0 || p.DailyLimitMinor <= 0 {
		return nil, fmt.Errorf("%w: available_minor and daily_limit_minor are required", ErrInvalid)
	}
	unknown, err := pan.Generate(nil)
	if err != nil {
		return nil, err
	}
	expired := p.Plain
	expired.Expiry = "2001"
	eur := p.Plain.request(450, coffeeShop)
	eur.Currency = "EUR"
	cases := []struct {
		name, code string
		req        AuthRequest
	}{
		{"unknown_card", "14", Card{PAN: unknown, Expiry: "2912"}.request(450, coffeeShop)},
		{"expired_card", "54", expired.request(450, coffeeShop)},
		{"frozen_card", "62", p.Frozen.request(450, coffeeShop)},
		{"blocked_category", "57", p.Blocked.request(450, casino)},
		{"over_daily_limit", "61", p.Daily.request(p.DailyLimitMinor+1, coffeeShop)},
		{"insufficient_funds", "51", p.Plain.request(p.AvailableMinor+1, coffeeShop)},
		{"non_usd", "12", eur},
	}
	// Every card is checked before the first send, so a bad request leaves nothing in flight to replay on a retry.
	for _, c := range cases {
		if _, _, err := c.req.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
	}
	steps := make([]Step, 0, len(cases))
	for _, c := range cases {
		o, err := s.Authorize(ctx, c.req)
		if err != nil {
			return steps, fmt.Errorf("%s: %w", c.name, err)
		}
		steps = append(steps, step(c.name, c.code, o))
	}
	return steps, nil
}

// DuplicateRequestParams: one 0100 sent Copies times, the same message each time. Copies defaults to 3, AmountMinor to 450.
type DuplicateRequestParams struct {
	Card        Card  `json:"card"`
	AmountMinor int64 `json:"amount_minor"`
	Copies      int   `json:"copies"`
}

func (s *Sim) duplicateRequest(ctx context.Context, params json.RawMessage) ([]Step, error) {
	var p DuplicateRequestParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	copies := int(orDefault(int64(p.Copies), 3))
	if copies < 1 || copies > 10 {
		return nil, fmt.Errorf("%w: copies must be 1 to 10", ErrInvalid)
	}
	a, m, err := s.newAuthorization(ctx, p.Card.request(orDefault(p.AmountMinor, 450), coffeeShop))
	if err != nil {
		return nil, err
	}
	steps := make([]Step, 0, copies)
	for i := 1; i <= copies; i++ {
		// One after the other: identical messages in flight on one connection would share a waiter.
		o, err := s.deliver(ctx, a, m, s.lose.Load())
		if err != nil {
			return steps, err
		}
		steps = append(steps, step(fmt.Sprintf("send_%d", i), "", o))
		if o.TimedOut {
			break // the timeout reversal went out: a 0100 after it is never retried
		}
	}
	return steps, nil
}

// RaceLastFundsParams: Taps concurrent purchases, each on its own lifecycle, against one card. Taps defaults to 20,
// AmountMinor to 500. With funds for exactly one, one is approved and the rest get 51.
type RaceLastFundsParams struct {
	Card        Card  `json:"card"`
	AmountMinor int64 `json:"amount_minor"`
	Taps        int   `json:"taps"`
}

func (s *Sim) raceLastFunds(ctx context.Context, params json.RawMessage) ([]Step, error) {
	var p RaceLastFundsParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	taps := int(orDefault(int64(p.Taps), 20))
	if taps < 1 || taps > 200 {
		return nil, fmt.Errorf("%w: taps must be 1 to 200", ErrInvalid)
	}
	req := p.Card.request(orDefault(p.AmountMinor, 500), coffeeShop)
	steps := make([]Step, taps)
	errs := make([]error, taps)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range taps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			o, err := s.Authorize(ctx, req)
			steps[i], errs[i] = step(fmt.Sprintf("tap_%d", i+1), "", o), err
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return steps, err
		}
	}
	return steps, nil
}

// ReversalParams: an approved purchase, a reversal, the same reversal again, then a purchase whose reply is lost, so
// the network sends a timeout reversal. AmountMinor defaults to 450.
type ReversalParams struct {
	Card        Card  `json:"card"`
	AmountMinor int64 `json:"amount_minor"`
}

func (s *Sim) reversalScenario(ctx context.Context, params json.RawMessage) ([]Step, error) {
	var p ReversalParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	req := p.Card.request(orDefault(p.AmountMinor, 450), coffeeShop)
	var steps []Step
	tap, err := s.authorize(ctx, req, false)
	if err != nil {
		return steps, err
	}
	steps = append(steps, step("tap", "00", tap))
	for _, name := range []string{"reversal", "reversal_again"} {
		r, err := s.Reverse(ctx, ReverseRequest{LifecycleID: tap.LifecycleID})
		if err != nil {
			return steps, err
		}
		steps = append(steps, step(name, "00", r))
	}
	lost, err := s.authorize(ctx, req, true)
	steps = append(steps, step("tap_reply_lost", "", lost))
	return steps, err
}
