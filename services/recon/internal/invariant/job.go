// Package invariant checks INV-8 every minute, between recon's runs, and exports the verdict as the gauge
// drizzle_invariant_ok{invariant="INV-8"}. A run opens backing_shortfall; the job only reports, so a shortfall shows
// on the dashboard before the next close.
package invariant

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
)

// Interval is how often the job checks.
const Interval = time.Minute

var inv8 = metric.WithAttributes(attribute.String("invariant", "INV-8"))

// Job checks INV-8 from the ledger's trial balance and treasury's dust. A broken invariant is logged and reported,
// never a reason to stop serving.
type Job struct {
	ledger   ledgerv1.LedgerServiceClient
	treasury treasuryv1.TreasuryServiceClient

	mu      sync.Mutex
	checked bool
	ok      bool
}

// New returns a Job over the ledger and treasury clients.
func New(ledger ledgerv1.LedgerServiceClient, treasury treasuryv1.TreasuryServiceClient) *Job {
	return &Job{ledger: ledger, treasury: treasury}
}

// Register exports drizzle_invariant_ok on the meter. The point is absent until a check has run, so a job that never
// ran is not mistaken for a healthy one.
func (j *Job) Register(meter metric.Meter) error {
	_, err := meter.Int64ObservableGauge("drizzle_invariant_ok",
		metric.WithDescription("1 when the last check found the invariant holding, 0 when it found it broken."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			j.mu.Lock()
			defer j.mu.Unlock()
			if !j.checked {
				return nil
			}
			v := int64(0)
			if j.ok {
				v = 1
			}
			o.Observe(v, inv8)
			return nil
		}))
	return err
}

// Tick checks once. A read that fails returns its error and leaves the gauge as it was: it learned nothing.
func (j *Job) Tick(ctx context.Context) error {
	tb, err := j.ledger.TrialBalance(ctx, &ledgerv1.TrialBalanceRequest{})
	if err != nil {
		return err
	}
	chain, err := j.treasury.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
	if err != nil {
		return err
	}
	f, broken := match.Backing(match.LedgerBalances(tb.GetAccounts()), chain.GetDustBase())
	if broken {
		slog.Error("INV-8 broken: customer balances are not fully backed", "detail", f.Detail)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.checked, j.ok = true, !broken
	return nil
}

// Run ticks every Interval, once straight away, until ctx ends.
func (j *Job) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		tick, cancel := context.WithTimeout(ctx, Interval)
		if err := j.Tick(tick); err != nil && ctx.Err() == nil {
			slog.Warn("INV-8 check could not read the ledger or treasury", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
