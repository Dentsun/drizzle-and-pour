package cardauthtest

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
)

// sleep waits d or until ctx ends, and reports whether it waited the whole time.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func serve(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	register(srv)
	go func() { _ = srv.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); srv.Stop() })
	return conn
}

// Release is one policy.Release call.
type Release struct{ Lifecycle, Stan string }

// FakePolicy is a PolicyService with settable delay and answers, behind a real gRPC listener. card-auth may not
// import the real policy service, so it stands in; the real pair meets in the end-to-end suite.
type FakePolicy struct {
	policyv1.UnimplementedPolicyServiceServer
	mu            sync.Mutex
	delay         time.Duration
	authorize     func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error)
	releaseErr    error
	authorizeReqs []*policyv1.AuthorizeRequest
	releases      []Release
}

// StartFakePolicy serves a FakePolicy that approves every card as account "acct-1" (ledger account "ledger-1").
func StartFakePolicy(t *testing.T) (*FakePolicy, policyv1.PolicyServiceClient) {
	t.Helper()
	f := &FakePolicy{}
	conn := serve(t, func(s *grpc.Server) { policyv1.RegisterPolicyServiceServer(s, f) })
	return f, policyv1.NewPolicyServiceClient(conn)
}

// SetDelay makes every Authorize and Release wait d before answering.
func (f *FakePolicy) SetDelay(d time.Duration) { f.mu.Lock(); f.delay = d; f.mu.Unlock() }

// SetAuthorize replaces the answer to Authorize.
func (f *FakePolicy) SetAuthorize(fn func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error)) {
	f.mu.Lock()
	f.authorize = fn
	f.mu.Unlock()
}

// Decline makes Authorize decline every request with reason.
func (f *FakePolicy) Decline(reason commonv1.Reason) {
	f.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		return &policyv1.AuthorizeResponse{Reason: reason, AccountId: "acct-1", LedgerAccountId: "ledger-1"}, nil
	})
}

// FailRelease makes Release answer err until it is set to nil.
func (f *FakePolicy) FailRelease(err error) { f.mu.Lock(); f.releaseErr = err; f.mu.Unlock() }

// AuthorizeRequests are the Authorize calls received, in order.
func (f *FakePolicy) AuthorizeRequests() []*policyv1.AuthorizeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*policyv1.AuthorizeRequest(nil), f.authorizeReqs...)
}

// Releases are the successful Release calls received, in order.
func (f *FakePolicy) Releases() []Release {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Release(nil), f.releases...)
}

func (f *FakePolicy) Authorize(ctx context.Context, req *policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
	f.mu.Lock()
	f.authorizeReqs = append(f.authorizeReqs, req)
	delay, fn := f.delay, f.authorize
	f.mu.Unlock()
	if !sleep(ctx, delay) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if fn != nil {
		return fn(req)
	}
	return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-1", LedgerAccountId: "ledger-1", DecisionId: "dec-1"}, nil
}

func (f *FakePolicy) Release(ctx context.Context, req *policyv1.ReleaseRequest) (*policyv1.ReleaseResponse, error) {
	f.mu.Lock()
	delay, fail := f.delay, f.releaseErr
	f.mu.Unlock()
	if !sleep(ctx, delay) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if fail != nil {
		return nil, fail
	}
	f.mu.Lock()
	f.releases = append(f.releases, Release{req.GetLifecycleId(), req.GetStan()})
	f.mu.Unlock()
	return &policyv1.ReleaseResponse{}, nil
}

// Refusal returns a status error carrying a LedgerError, the way the real ledger refuses.
func Refusal(code codes.Code, reason commonv1.Reason) error {
	st := status.New(code, "refused")
	if withDetail, err := st.WithDetails(&ledgerv1.LedgerError{Reason: reason}); err == nil {
		st = withDetail
	}
	return st.Err()
}

type fakeHold struct {
	id               string
	accountID        string
	authorized, held int64
	status           ledgerv1.HoldStatus
	expiresAt        time.Time
	incrementAmounts map[string]int64
	voidedIncrements map[string]bool
}

func (h *fakeHold) proto(lifecycle string) *ledgerv1.Hold {
	return &ledgerv1.Hold{
		Id: h.id, AccountId: h.accountID, LifecycleId: lifecycle, AuthorizedMinor: h.authorized, HeldMinor: h.held,
		Status: h.status, ExpiresAt: timestamppb.New(h.expiresAt),
	}
}

// FakeLedger is a LedgerService for the hold calls with the real refusals: funds, a tombstone for a lifecycle
// reversed first, an increment voided once, and replies stored by idempotency key.
type FakeLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	mu       sync.Mutex
	funds    int64
	holds    map[string]*fakeHold // by lifecycle
	replies  map[string]*ledgerv1.Hold
	nextID   int
	delay    time.Duration
	lateFx   bool
	failWith map[string]error // by method

	placeHolds []*ledgerv1.PlaceHoldRequest
	increments []*ledgerv1.IncrementHoldRequest
	releases   []*ledgerv1.ReleaseHoldRequest

	placing, peakPlacing int // PlaceHold calls in flight, and the most at once
}

// StartFakeLedger serves a FakeLedger with the given available funds in minor units.
func StartFakeLedger(t *testing.T, funds int64) (*FakeLedger, ledgerv1.LedgerServiceClient) {
	t.Helper()
	f := &FakeLedger{funds: funds, holds: map[string]*fakeHold{}, replies: map[string]*ledgerv1.Hold{}, failWith: map[string]error{}}
	conn := serve(t, func(s *grpc.Server) { ledgerv1.RegisterLedgerServiceServer(s, f) })
	return f, ledgerv1.NewLedgerServiceClient(conn)
}

// SetDelay makes every hold call wait d. With late set the call does its work first and then waits, so a caller
// that gives up has still changed the ledger, as a slow commit would.
func (f *FakeLedger) SetDelay(d time.Duration, late bool) {
	f.mu.Lock()
	f.delay, f.lateFx = d, late
	f.mu.Unlock()
}

// Fail makes method ("PlaceHold", "IncrementHold" or "ReleaseHold") answer err before doing anything, until it is
// set to nil.
func (f *FakeLedger) Fail(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failWith, method)
		return
	}
	f.failWith[method] = err
}

// Funds is what is still available.
func (f *FakeLedger) Funds() int64 { f.mu.Lock(); defer f.mu.Unlock(); return f.funds }

// Held is the held amount of a lifecycle, 0 when there is no hold.
func (f *FakeLedger) Held(lifecycle string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h := f.holds[lifecycle]; h != nil {
		return h.held
	}
	return 0
}

// HoldStatus is the status of a lifecycle's hold, unspecified when there is none.
func (f *FakeLedger) HoldStatus(lifecycle string) ledgerv1.HoldStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h := f.holds[lifecycle]; h != nil {
		return h.status
	}
	return ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED
}

// PlaceHolds, Increments and Releases are the calls received, in order, including repeats and refused ones.
func (f *FakeLedger) PlaceHolds() []*ledgerv1.PlaceHoldRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.PlaceHoldRequest(nil), f.placeHolds...)
}

// PeakPlaceHolds is the most PlaceHold calls that were in flight at once.
func (f *FakeLedger) PeakPlaceHolds() int { f.mu.Lock(); defer f.mu.Unlock(); return f.peakPlacing }

func (f *FakeLedger) Increments() []*ledgerv1.IncrementHoldRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.IncrementHoldRequest(nil), f.increments...)
}

func (f *FakeLedger) Releases() []*ledgerv1.ReleaseHoldRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.ReleaseHoldRequest(nil), f.releases...)
}

// enter records nothing itself: it applies the injected failure and, for an early delay, waits. It returns the
// delay still owed after the work when late effects are on.
func (f *FakeLedger) enter(ctx context.Context, method string) (after time.Duration, err error) {
	f.mu.Lock()
	delay, late, fail := f.delay, f.lateFx, f.failWith[method]
	f.mu.Unlock()
	if fail != nil {
		return 0, fail
	}
	if late {
		return delay, nil
	}
	if !sleep(ctx, delay) {
		return 0, status.FromContextError(ctx.Err()).Err()
	}
	return 0, nil
}

func (f *FakeLedger) PlaceHold(ctx context.Context, req *ledgerv1.PlaceHoldRequest) (*ledgerv1.PlaceHoldResponse, error) {
	f.mu.Lock()
	f.placeHolds = append(f.placeHolds, req)
	f.placing++
	f.peakPlacing = max(f.peakPlacing, f.placing)
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.placing--; f.mu.Unlock() }()
	after, err := f.enter(ctx, "PlaceHold")
	if err != nil {
		return nil, err
	}
	hold, err := f.placeHold(req)
	_ = sleep(context.WithoutCancel(ctx), after)
	if err != nil {
		return nil, err
	}
	return &ledgerv1.PlaceHoldResponse{Hold: hold}, nil
}

func (f *FakeLedger) placeHold(req *ledgerv1.PlaceHoldRequest) (*ledgerv1.Hold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.replies[req.GetIdempotencyKey()]; ok {
		return r, nil
	}
	if h := f.holds[req.GetLifecycleId()]; h != nil && h.accountID == "" {
		return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	}
	amount := req.GetAmount().GetAmountMinor()
	if amount > f.funds {
		return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	}
	f.funds -= amount
	f.nextID++
	h := &fakeHold{
		id: fmt.Sprintf("hold-%d", f.nextID), accountID: req.GetAccountId(),
		authorized: amount, held: amount, status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, expiresAt: req.GetExpiresAt().AsTime(),
		incrementAmounts: map[string]int64{}, voidedIncrements: map[string]bool{},
	}
	f.holds[req.GetLifecycleId()] = h
	p := h.proto(req.GetLifecycleId())
	f.replies[req.GetIdempotencyKey()] = p
	return p, nil
}

func (f *FakeLedger) IncrementHold(ctx context.Context, req *ledgerv1.IncrementHoldRequest) (*ledgerv1.IncrementHoldResponse, error) {
	f.mu.Lock()
	f.increments = append(f.increments, req)
	f.mu.Unlock()
	after, err := f.enter(ctx, "IncrementHold")
	if err != nil {
		return nil, err
	}
	hold, err := f.incrementHold(req)
	_ = sleep(context.WithoutCancel(ctx), after)
	if err != nil {
		return nil, err
	}
	return &ledgerv1.IncrementHoldResponse{Hold: hold}, nil
}

func (f *FakeLedger) incrementHold(req *ledgerv1.IncrementHoldRequest) (*ledgerv1.Hold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.replies[req.GetIdempotencyKey()]; ok {
		return r, nil
	}
	h := f.holds[req.GetLifecycleId()]
	switch {
	case h == nil:
		return nil, Refusal(codes.NotFound, commonv1.Reason_REASON_HOLD_NOT_FOUND)
	case h.status != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE:
		return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	}
	amount := req.GetAmount().GetAmountMinor()
	if amount > f.funds {
		return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	}
	f.funds -= amount
	h.authorized += amount
	h.held += amount
	h.incrementAmounts[req.GetIdempotencyKey()] = amount
	p := h.proto(req.GetLifecycleId())
	f.replies[req.GetIdempotencyKey()] = p
	return p, nil
}

func (f *FakeLedger) ReleaseHold(ctx context.Context, req *ledgerv1.ReleaseHoldRequest) (*ledgerv1.ReleaseHoldResponse, error) {
	f.mu.Lock()
	f.releases = append(f.releases, req)
	f.mu.Unlock()
	after, err := f.enter(ctx, "ReleaseHold")
	if err != nil {
		return nil, err
	}
	hold, err := f.releaseHold(req)
	_ = sleep(context.WithoutCancel(ctx), after)
	if err != nil {
		return nil, err
	}
	return &ledgerv1.ReleaseHoldResponse{Hold: hold}, nil
}

func (f *FakeLedger) releaseHold(req *ledgerv1.ReleaseHoldRequest) (*ledgerv1.Hold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.replies[req.GetIdempotencyKey()]; ok {
		return r, nil
	}
	lifecycle := req.GetLifecycleId()
	h := f.holds[lifecycle]
	if h == nil {
		if req.GetIncrementKey() != "" {
			return nil, nil
		}
		// A tombstone: reversed, with no account, so a later PlaceHold is refused.
		h = &fakeHold{id: "tombstone", status: ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, incrementAmounts: map[string]int64{}, voidedIncrements: map[string]bool{}}
		f.holds[lifecycle] = h
		p := h.proto(lifecycle)
		f.replies[req.GetIdempotencyKey()] = p
		return p, nil
	}
	if key := req.GetIncrementKey(); key != "" {
		if h.voidedIncrements[key] {
			return h.proto(lifecycle), nil
		}
		if h.status != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
			return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
		}
		amount := min(h.incrementAmounts[key], h.held)
		h.voidedIncrements[key] = true
		h.held -= amount
		h.authorized -= amount
		f.funds += amount
		p := h.proto(lifecycle)
		f.replies[req.GetIdempotencyKey()] = p
		return p, nil
	}
	if h.status != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
		return nil, Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	}
	amount := req.GetAmountMinor()
	if amount == 0 || amount >= h.held {
		amount = h.held
		h.status = ledgerv1.HoldStatus_HOLD_STATUS_REVERSED
	} else {
		h.authorized -= amount
	}
	h.held -= amount
	f.funds += amount
	p := h.proto(lifecycle)
	f.replies[req.GetIdempotencyKey()] = p
	return p, nil
}
