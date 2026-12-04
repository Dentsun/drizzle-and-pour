//go:build integration

package invariantjob_test

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/invariantjob"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/replay"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

func seed(t *testing.T, d *ledgertest.DB) {
	t.Helper()
	ctx := context.Background()
	svc := service.New(d.App)
	if _, err := svc.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: "customer:alice"}); err != nil {
		t.Fatal(err)
	}
	_, err := svc.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: "fund", Type: "deposit_usdc", BusinessDate: "2026-12-04",
		Entries: []*ledgerv1.Entry{
			{AccountCode: "deposit_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 500},
			{AccountCode: "customer:alice", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 500},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func metric(j *invariantjob.Job, name string) string {
	rec := httptest.NewRecorder()
	j.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			return v
		}
	}
	return "absent"
}

func TestInvariantJob_DetectsCorruptedBalance(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	job := invariantjob.New(d.App, time.Minute)
	ctx := context.Background()

	if got := metric(job, "ledger_invariant_ok"); got != "absent" {
		t.Fatalf("before the first tick ledger_invariant_ok = %s, want absent", got)
	}
	if r, err := job.Tick(ctx); err != nil || !r.OK() || metric(job, "ledger_invariant_ok") != "1" {
		t.Fatalf("clean ledger: report %+v, err %v, gauge %s; want ok and 1", r.Mismatches, err, metric(job, "ledger_invariant_ok"))
	}

	// As the table owner, so the corruption does not depend on what ledger_app is allowed to write.
	const corrupt = `update balances set posted_minor = posted_minor + 1 where account_id = (select id from accounts where code = 'customer:alice')`
	if _, err := d.Owner.Exec(ctx, corrupt); err != nil {
		t.Fatal(err)
	}
	r, err := job.Tick(ctx)
	if err != nil || r.OK() {
		t.Fatalf("corrupted balance: report %+v, err %v; want mismatches", r.Mismatches, err)
	}
	if got := metric(job, "ledger_invariant_ok"); got != "0" {
		t.Fatalf("ledger_invariant_ok = %s after corruption, want 0", got)
	}
	if got := metric(job, "ledger_invariant_failures_total"); got != "1" {
		t.Fatalf("ledger_invariant_failures_total = %s, want 1", got)
	}
	if !hasCheck(r, replay.PostedMinor) {
		t.Fatalf("report %+v does not name the drifted account", r.Mismatches)
	}

	if _, err := d.Owner.Exec(ctx, strings.Replace(corrupt, "+ 1", "- 1", 1)); err != nil {
		t.Fatal(err)
	}
	if r, err := job.Tick(ctx); err != nil || !r.OK() || metric(job, "ledger_invariant_ok") != "1" {
		t.Fatalf("restored ledger: report %+v, err %v, gauge %s; want ok and 1", r.Mismatches, err, metric(job, "ledger_invariant_ok"))
	}
}

func hasCheck(r replay.Report, check string) bool {
	for _, m := range r.Mismatches {
		if m.Check == check {
			return true
		}
	}
	return false
}

func TestInvariantJob_RunTicksUntilCancelled(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	job := invariantjob.New(d.App, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { job.Run(ctx); close(done) }()

	deadline := time.Now().Add(10 * time.Second)
	for metric(job, "ledger_invariant_ok") != "1" {
		if time.Now().After(deadline) {
			t.Fatal("the job never reported ledger_invariant_ok 1")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// Shutdown cancels a check that is still reading. That is not a database fault and must not count as one.
func TestInvariantJob_CancelledCheckIsNotAReadError(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	job := invariantjob.New(d.App, time.Minute)
	ctx := context.Background()

	// An exclusive lock as the owner holds the check's first read until the lock is released.
	lock, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `lock table transactions in access exclusive mode`); err != nil {
		t.Fatal(err)
	}
	tickCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := job.Tick(tickCtx); done <- err }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var blocked bool
		err := d.Owner.QueryRow(ctx, `select exists (select 1 from pg_stat_activity where wait_event_type = 'Lock' and datname = current_database())`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check never blocked on the lock")
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled check returned no error")
	}
	if got := metric(job, "ledger_invariant_check_errors_total"); got != "0" {
		t.Fatalf("ledger_invariant_check_errors_total = %s after a cancelled check, want 0", got)
	}
}
