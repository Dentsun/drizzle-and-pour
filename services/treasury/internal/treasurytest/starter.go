package treasurytest

import (
	"context"
	"errors"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/scanner"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// FakeStarter records workflow starts. It fails the first FailFirst starts as if Temporal were down, then answers Err
// when set; otherwise it answers the way Temporal does under REJECT_DUPLICATE: a second start of an ID is
// WorkflowExecutionAlreadyStarted.
type FakeStarter struct {
	FailFirst int
	Err       error

	mu     sync.Mutex
	starts []client.StartWorkflowOptions
	seen   map[string]bool
}

// ExecuteWorkflow implements the services' Starter interfaces.
func (f *FakeStarter) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, o)
	if f.FailFirst > 0 {
		f.FailFirst--
		return nil, errors.New("temporal unavailable")
	}
	if f.Err != nil {
		return nil, f.Err
	}
	if f.seen[o.ID] {
		return nil, serviceerror.NewWorkflowExecutionAlreadyStarted("workflow execution already started", "", "run-1")
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	f.seen[o.ID] = true
	return nil, nil
}

// Starts are every start asked for, repeats included.
func (f *FakeStarter) Starts() []client.StartWorkflowOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]client.StartWorkflowOptions(nil), f.starts...)
}

// Scanner is a block scanner over the Env with 10 confirmations and the default capital source (the zero address); its
// sweeps start on starter.
func (e *Env) Scanner(starter *FakeStarter) *scanner.Scanner {
	return &scanner.Scanner{
		Pool: e.Pool, Chain: e.Chain, Ledger: e.Ledger, Sweeps: starter, TaskQueue: transfer.TaskQueue, Clock: e.Clock,
		ChainID: anviltest.ChainID, Treasury: e.Treasury, CapitalSources: []common.Address{{}}, Confirmations: 10,
	}
}

// Sweeps are the Sweep activities over the Env.
func (e *Env) Sweeps() *sweep.Activities {
	return &sweep.Activities{
		Pool: e.Pool, Chain: e.Chain, Signer: e.Signer, Ledger: e.Ledger, Clock: e.Clock, ChainID: anviltest.ChainID,
		Treasury: e.Treasury, Token: e.Anvil.Token, Confirmations: 10,
	}
}
