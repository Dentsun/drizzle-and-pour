// Package ops holds what the dashboard's ops view needs from the services: the parts of the ledger, pour and recon gRPC
// clients it calls, the key each operator click is made under, and the store that makes a click take effect once.
package ops

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
)

// Ledger is the part of the ledger's gRPC client the ops view reads.
type Ledger interface {
	TrialBalance(ctx context.Context, in *ledgerv1.TrialBalanceRequest, opts ...grpc.CallOption) (*ledgerv1.TrialBalanceResponse, error)
	ListHolds(ctx context.Context, in *ledgerv1.ListHoldsRequest, opts ...grpc.CallOption) (*ledgerv1.ListHoldsResponse, error)
}

// Pour is the part of pour's gRPC client the ops view reads the days, the close schedule and a payment's clearing with,
// closes the open day through, and recovers a blocked day through.
type Pour interface {
	ListBatches(ctx context.Context, in *pourv1.ListBatchesRequest, opts ...grpc.CallOption) (*pourv1.ListBatchesResponse, error)
	GetBatch(ctx context.Context, in *pourv1.GetBatchRequest, opts ...grpc.CallOption) (*pourv1.GetBatchResponse, error)
	ResumeDay(ctx context.Context, in *pourv1.ResumeDayRequest, opts ...grpc.CallOption) (*pourv1.ResumeDayResponse, error)
	RetrySettlement(ctx context.Context, in *pourv1.RetrySettlementRequest, opts ...grpc.CallOption) (*pourv1.RetrySettlementResponse, error)
	ResolveUnverified(ctx context.Context, in *pourv1.ResolveUnverifiedRequest, opts ...grpc.CallOption) (*pourv1.ResolveUnverifiedResponse, error)
	ListClearingRecords(ctx context.Context, in *pourv1.ListClearingRecordsRequest, opts ...grpc.CallOption) (*pourv1.ListClearingRecordsResponse, error)
	CloseNow(ctx context.Context, in *pourv1.CloseNowRequest, opts ...grpc.CallOption) (*pourv1.CloseNowResponse, error)
	GetCloseSchedule(ctx context.Context, in *pourv1.GetCloseScheduleRequest, opts ...grpc.CallOption) (*pourv1.GetCloseScheduleResponse, error)
}

// Recon is the part of recon's gRPC client the ops view lists and resolves exceptions with, and reads a day's run from.
type Recon interface {
	GetRun(ctx context.Context, in *reconv1.GetRunRequest, opts ...grpc.CallOption) (*reconv1.GetRunResponse, error)
	ListExceptions(ctx context.Context, in *reconv1.ListExceptionsRequest, opts ...grpc.CallOption) (*reconv1.ListExceptionsResponse, error)
	ResolveException(ctx context.Context, in *reconv1.ResolveExceptionRequest, opts ...grpc.CallOption) (*reconv1.ResolveExceptionResponse, error)
}

// Clients are the services the ops view talks to: the ledger, pour and recon over gRPC, and network-sim over HTTP for
// the payouts. A nil Network leaves the payout hop of a payment unanswered.
type Clients struct {
	Ledger  Ledger
	Pour    Pour
	Recon   Recon
	Network Network
}

// Dial opens lazy plaintext connections to the three ops ports, which are local or on the demo network (like
// drizzlectl's). opsAuth carries the operator's credentials to pour and recon (platform/opsauth); the ledger gets none.
// close closes all three.
func Dial(ledger, pour, recon string, opsAuth grpc.DialOption) (c Clients, closeAll func() error, err error) {
	var conns []*grpc.ClientConn
	closeAll = func() error {
		var errs []error
		for _, conn := range conns {
			errs = append(errs, conn.Close())
		}
		return errors.Join(errs...)
	}
	for _, d := range []struct {
		target string
		auth   grpc.DialOption
	}{{ledger, grpc.EmptyDialOption{}}, {pour, opsAuth}, {recon, opsAuth}} {
		conn, err := grpc.NewClient(d.target, grpc.WithTransportCredentials(insecure.NewCredentials()), d.auth)
		if err != nil {
			_ = closeAll()
			return Clients{}, nil, err
		}
		conns = append(conns, conn)
	}
	return Clients{
		Ledger: ledgerv1.NewLedgerServiceClient(conns[0]),
		Pour:   pourv1.NewPourServiceClient(conns[1]),
		Recon:  reconv1.NewReconServiceClient(conns[2]),
	}, closeAll, nil
}

// Key is an operator click's key, "ops:<action>:<date>:<batch updated_at>". updated_at is the batch's as the page
// showed it, in Unix microseconds (Postgres keeps microseconds, so the value round-trips exactly): a double click
// carries the same key, and a click on a day that has changed since the page was drawn carries another.
func Key(action, date string, updatedAt time.Time) string {
	return "ops:" + action + ":" + date + ":" + strconv.FormatInt(updatedAt.UnixMicro(), 10)
}

const (
	// onceLimit is how many keys Once remembers.
	onceLimit = 1024
	// OnceKeep is how long Once remembers a successful call: long enough to absorb a double click, short enough that a
	// deliberate later click goes through. A resumed day that blocks again for the same reason keeps its updated_at
	// (pour writes the batch only on a change), so its next Resume carries the same key and must reach pour.
	OnceKeep = 30 * time.Second
)

// Once runs each key's call at most once and gives every caller with that key the first call's result: callers that
// arrive while it runs wait for it, and callers within OnceKeep of its success get it from memory. A call that fails is
// forgotten, so the click can be sent again.
//
// shortcut: memory of one process, the newest 1024 keys; a restart forgets them. Safe because each action is idempotent
// at its service as well (pour's retry and resolve-unverified keys, ResumeDay's repeat rule, CloseNow's nominal time)
// and a click on a changed day is refused as stale. Move it to a table if the dashboard ever runs as more than one replica.
type Once struct {
	// Now is the clock; nil means time.Now.
	Now   func() time.Time
	mu    sync.Mutex
	calls map[string]*onceCall
	order []string
}

type onceCall struct {
	done   chan struct{}
	ended  time.Time // set under the lock when the call succeeds
	result string
	err    error
}

func (o *Once) now() time.Time {
	if o.Now == nil {
		return time.Now()
	}
	return o.Now()
}

// Do runs call under key unless it is running or succeeded within OnceKeep, and returns its result.
func (o *Once) Do(key string, call func() (string, error)) (string, error) {
	o.mu.Lock()
	if o.calls == nil {
		o.calls = map[string]*onceCall{}
	}
	if c, ok := o.calls[key]; ok {
		if c.ended.IsZero() || o.now().Sub(c.ended) < OnceKeep {
			o.mu.Unlock()
			<-c.done
			return c.result, c.err
		}
		o.forget(key)
	}
	c := &onceCall{done: make(chan struct{})}
	o.calls[key] = c
	o.order = append(o.order, key)
	if len(o.order) > onceLimit {
		delete(o.calls, o.order[0])
		o.order = o.order[1:]
	}
	o.mu.Unlock()

	c.result, c.err = call()
	o.mu.Lock()
	switch {
	case c.err == nil:
		c.ended = o.now()
	case o.calls[key] == c:
		o.forget(key)
	}
	o.mu.Unlock()
	close(c.done)
	return c.result, c.err
}

// forget drops key; o.mu is held.
func (o *Once) forget(key string) {
	delete(o.calls, key)
	o.order = slices.DeleteFunc(o.order, func(k string) bool { return k == key })
}
