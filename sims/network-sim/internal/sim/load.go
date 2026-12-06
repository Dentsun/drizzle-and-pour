package sim

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/load"
)

// LoadCard is a card to tap. The caller prepares the cards (issued and funded): network-sim never calls Drizzle.
type LoadCard struct {
	PAN    string `json:"pan"`
	Expiry string `json:"expiry"`
}

// LoadRequest asks for a run of authorizations, one every 1/rate seconds, rotating through the cards.
type LoadRequest struct {
	Cards           []LoadCard `json:"cards"`
	RatePerSecond   int        `json:"rate_per_second"`
	DurationSeconds int        `json:"duration_seconds"`
	// AmountMinor is each tap's amount; zero means 100.
	AmountMinor int64 `json:"amount_minor"`
	// MerchantID is one of the scripted merchants; empty means SIMCOFFEE000001.
	MerchantID string `json:"merchant_id"`
}

const (
	maxLoadCards      = 1000
	defaultLoadAmount = 100
	defaultLoadMerch  = "SIMCOFFEE000001"
)

func (r LoadRequest) validate() (AuthRequest, error) {
	if err := (load.Config{Rate: r.RatePerSecond, Seconds: r.DurationSeconds}).Validate(); err != nil {
		return AuthRequest{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	if len(r.Cards) < 1 || len(r.Cards) > maxLoadCards {
		return AuthRequest{}, fmt.Errorf("%w: cards must hold 1 to %d cards", ErrInvalid, maxLoadCards)
	}
	tap := AuthRequest{AmountMinor: r.AmountMinor, MerchantID: r.MerchantID}
	if tap.AmountMinor == 0 {
		tap.AmountMinor = defaultLoadAmount
	}
	if tap.MerchantID == "" {
		tap.MerchantID = defaultLoadMerch
	}
	for i, c := range r.Cards {
		tap.PAN, tap.Expiry = c.PAN, c.Expiry
		if _, _, err := tap.validate(); err != nil {
			return AuthRequest{}, fmt.Errorf("card %d: %w", i, err)
		}
	}
	return tap, nil
}

// RunLoad sends the run's authorizations through Authorize, so each one is stored and answered as any tap is, and times
// only the wait between the 0100 going out and the 0110 coming back: that is what card-auth's own latency is part of,
// without this simulator's database calls.
func (s *Sim) RunLoad(ctx context.Context, in LoadRequest) (load.Result, error) {
	tap, err := in.validate()
	if err != nil {
		return load.Result{}, err
	}
	if _, err := s.merchant(ctx, tap.MerchantID); err != nil {
		return load.Result{}, err
	}
	var logFirst sync.Once
	res, err := load.Run(ctx, load.Config{Rate: in.RatePerSecond, Seconds: in.DurationSeconds}, func(ctx context.Context, i int) load.Sample {
		req := tap
		req.PAN, req.Expiry = in.Cards[i%len(in.Cards)].PAN, in.Cards[i%len(in.Cards)].Expiry
		out, err := s.Authorize(ctx, req)
		if err != nil {
			logFirst.Do(func() {
				slog.Warn("load: a tap failed, further failures are counted but not logged", "err", err)
			})
			return load.Sample{Failed: true}
		}
		return load.Sample{Latency: out.SendLatency, Code: out.ResponseCode, Failed: out.TimedOut}
	})
	return res, err
}
