//go:build integration

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/cardauthtest"
)

// pendingVoid puts a hold on the fake ledger and a void_pending row for it, the state a timed-out message leaves.
func (e *env) pendingVoid(n int, amount int64) string {
	e.t.Helper()
	p := tap{lifecycle: lc(n), stan: stanOf(n), amount: amount}
	_, err := e.ledgerClient.PlaceHold(context.Background(), &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: "hold:" + lc(n), AccountId: "ledger-1", LifecycleId: lc(n), Amount: &commonv1.Money{AmountMinor: amount, Currency: "USD"},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.insertRow(p.key(), kindAuth, lc(n), stanOf(n), statusVoidPending, amount, time.Now())
	return p.key()
}

func TestVoid_PolicyDown_RetriesUntilBothSucceed(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	key := e.pendingVoid(1, 450)
	e.policy.FailRelease(status.Error(codes.Unavailable, "down"))

	if n := e.h.VoidPending(context.Background()); n != 0 {
		t.Fatalf("voided %d rows while policy was down", n)
	}
	if row := e.row(key); row.Status != statusVoidPending {
		t.Fatalf("row status %s, want it left void_pending", row.Status)
	}
	e.policy.FailRelease(nil)

	if n := e.h.VoidPending(context.Background()); n != 1 {
		t.Fatalf("voided %d rows once policy was back, want 1", n)
	}
	if row := e.row(key); row.Status != statusVoided {
		t.Errorf("row status %s, want voided", row.Status)
	}
	if got := len(e.policy.Releases()); got != 1 {
		t.Errorf("%d policy releases, want 1", got)
	}
	if e.ledger.Held(lc(1)) != 0 || e.ledger.Funds() != 1_000_000 {
		t.Errorf("held %d funds %d: the hold was not released exactly once", e.ledger.Held(lc(1)), e.ledger.Funds())
	}
}

func TestVoid_LedgerAlreadyEnded_CountsAsReleased(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	key := e.pendingVoid(1, 450)
	e.ledger.Fail("ReleaseHold", cardauthtest.Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE))

	if n := e.h.VoidPending(context.Background()); n != 1 {
		t.Fatalf("voided %d rows, want 1", n)
	}
	if row := e.row(key); row.Status != statusVoided {
		t.Errorf("row status %s, want voided", row.Status)
	}
}

func TestVoid_StuckRowDoesNotStarveTheOthers(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	stuck := e.pendingVoid(1, 450)
	time.Sleep(5 * time.Millisecond)
	ok := e.pendingVoid(2, 450)
	e.ledger.Fail("ReleaseHold", status.Error(codes.Internal, "boom"))
	e.h.VoidPending(context.Background()) // the oldest row fails and goes to the back
	e.ledger.Fail("ReleaseHold", nil)

	e.h.VoidPending(context.Background())

	if e.row(stuck).Status != statusVoided || e.row(ok).Status != statusVoided {
		t.Errorf("rows: %s and %s, want both voided", e.row(stuck).Status, e.row(ok).Status)
	}
}

func TestVoid_TwoReplicas_OneEffect(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	const rows = 6
	for i := 1; i <= rows; i++ {
		e.pendingVoid(i, 450)
	}
	// A second replica: its own handler and pool on the same database and the same downstream services.
	other, err := New(e.db.AppPool(2), clock.System(), e.policyClient, e.ledgerClient, e.opts)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for _, h := range []*Handler{e.h, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := h.VoidPending(context.Background())
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	// A pass can end early when the other replica holds the next row; a later pass picks up what is left.
	total += e.h.VoidPending(context.Background())

	if total != rows {
		t.Errorf("replicas voided %d rows, want %d", total, rows)
	}
	if got := len(e.ledger.Releases()); got != rows {
		t.Errorf("%d ledger releases for %d rows: a row was worked twice", got, rows)
	}
	if got := len(e.policy.Releases()); got != rows {
		t.Errorf("%d policy releases for %d rows", got, rows)
	}
	if e.ledger.Funds() != 1_000_000 {
		t.Errorf("funds %d, want every hold released once", e.ledger.Funds())
	}
}
