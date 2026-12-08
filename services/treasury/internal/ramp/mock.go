package ramp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// Mock is the local provider: Anvil account 5, unlocked, chain 31337 only. Its transfer to treasury is a transfers row
// of kind ramp under the order key, planned on the provider's own nonce and driven by the transfer activities as plain
// calls, so every attempt is stored before it is sent, a stuck one is signed again on the same nonce, and a reorg
// resends the stored bytes. It is never registered with Temporal: its method names would clash with transfer's.
type Mock struct {
	pool                      *pgxpool.Pool
	chain                     chain.Adapter
	acts                      *transfer.Activities
	provider, token, treasury common.Address
	clock                     clock.Clock

	mu     sync.Mutex
	faults Faults
}

// MaxDelay caps the delay switch below RampSend's one-minute timeout, so a slow provider never becomes one that always
// times out.
const MaxDelay = 30 * time.Second

// Faults are the mock provider's switches, held in memory, so a restart turns them off.
type Faults struct {
	// Delay is how long each Send waits before it does anything.
	Delay time.Duration
	// FailNext is how many of the next Sends refuse with ErrFailed, before anything is stored or sent.
	FailNext int
}

// SetFaults replaces the switches and returns what it now holds.
func (m *Mock) SetFaults(f Faults) Faults {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.faults = f
	return f
}

// Faults returns the switches as they stand.
func (m *Mock) Faults() Faults {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.faults
}

// injected waits out the delay, then takes one injected failure if any is left. A send whose context ends during the
// delay takes none.
func (m *Mock) injected(ctx context.Context, key string) error {
	if d := m.Faults().Delay; d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.faults.FailNext == 0 {
		return nil
	}
	m.faults.FailNext--
	return fmt.Errorf("%w: injected provider failure for %s", ErrFailed, key)
}

// NewMock refuses any chain but Anvil's, and transfer activities that cannot sign as an unlocked account.
func NewMock(chainID uint64, pool *pgxpool.Pool, c chain.Adapter, acts *transfer.Activities, provider, token, treasury common.Address, clk clock.Clock) (*Mock, error) {
	if chainID != chain.LocalChainID {
		return nil, fmt.Errorf("ramp: the mock provider runs on chain %d only, not %d", chain.LocalChainID, chainID)
	}
	if acts == nil || acts.Unlocked == nil {
		return nil, errors.New("ramp: the mock provider needs transfer activities with an unlocked signer")
	}
	return &Mock{pool: pool, chain: c, acts: acts, provider: provider, token: token, treasury: treasury, clock: clk}, nil
}

var _ Provider = (*Mock)(nil)

// Send implements Provider: it plans the transfer (a repeat finds the stored row and its nonce), then signs and sends
// attempt 1 while the row is an intent. A submitted row is not sent again here: Await resends its latest bytes. The
// fault switches act first.
func (m *Mock) Send(ctx context.Context, key string, base int64) (uint64, error) {
	if err := m.injected(ctx, key); err != nil {
		return 0, err
	}
	in, err := transfer.RampIntent(key, m.provider, m.token, m.treasury, base, m.clock.Now())
	if err != nil {
		return 0, err
	}
	t, err := transfer.Plan(ctx, m.pool, m.chain, in)
	if errors.Is(err, transfer.ErrIntentMismatch) {
		return 0, fmt.Errorf("%w: %v", ErrFailed, err)
	}
	if err != nil {
		return 0, err
	}
	if finalFailed(t.Status) {
		return 0, fmt.Errorf("%w: provider transfer %s is %s", ErrFailed, key, t.Status)
	}
	if t.Status == "intent" {
		if err := m.signAndSubmit(ctx, key, 1); err != nil {
			return 0, err
		}
	}
	return uint64(t.Nonce), nil //nolint:gosec // G115: checked non-negative by the schema
}

// Await implements Provider: one look at the chain through the transfer loop's Await, ending the row as the Transfer
// workflow would (Confirm, Fail or MarkUnverified), and signing a stuck transfer again with higher fees.
func (m *Mock) Await(ctx context.Context, key string) (string, error) {
	q := db.New(m.pool)
	t, err := q.GetTransfer(ctx, key)
	if err != nil {
		return "", err
	}
	switch {
	case t.Status == transfer.Confirmed:
		return t.TxHash, nil
	case finalFailed(t.Status):
		return "", fmt.Errorf("%w: provider transfer %s is %s", ErrFailed, key, t.Status)
	case t.Status == "intent":
		return "", ErrPending
	}
	o, err := m.acts.Await(ctx, key)
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.Type() == transfer.ErrTypePending {
		return "", ErrPending
	}
	if err != nil {
		return "", err
	}
	switch o.Verdict {
	case transfer.Stuck:
		attempts, err := q.ListAttempts(ctx, key)
		if err != nil {
			return "", err
		}
		if err := m.signAndSubmit(ctx, key, len(attempts)+1); err != nil {
			return "", err
		}
		return "", ErrPending
	case transfer.Reverted:
		if err := m.acts.Fail(ctx, key); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: provider transfer %s reverted", ErrFailed, key)
	case transfer.Unverified:
		if err := m.acts.MarkUnverified(ctx, key); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: provider transfer %s unverified: %s", ErrFailed, key, o.Cause)
	}
	if err := m.acts.Confirm(ctx, key, o); err != nil {
		return "", err
	}
	return o.TxHash, nil
}

// signAndSubmit signs attempt n through the node and sends it. A non-retryable signing error (a mismatch, or a chain
// that is not Anvil's) can never succeed, so it counts as a provider failure.
func (m *Mock) signAndSubmit(ctx context.Context, key string, n int) error {
	_, err := m.acts.Sign(ctx, key, n)
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.NonRetryable() {
		return fmt.Errorf("%w: %v", ErrFailed, err)
	}
	if err != nil {
		return err
	}
	return m.acts.Submit(ctx, key, n)
}

func finalFailed(status string) bool {
	return status == "failed" || status == transfer.Unverified || status == "cancelled" || status == "cancelling"
}
