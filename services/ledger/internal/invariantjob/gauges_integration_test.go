//go:build integration

package invariantjob_test

import (
	"context"
	"testing"
	"time"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/invariantjob"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func usd(minor int64) *commonv1.Money { return &commonv1.Money{AmountMinor: minor, Currency: "USD"} }

func TestSampler_ReportsActiveHolds(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	svc := service.New(d.App)
	job := invariantjob.New(d.App, time.Minute)
	ctx := context.Background()

	if got := metric(job, "drizzle_ledger_holds_active"); got != "absent" {
		t.Fatalf("before the first sample the holds gauge = %s, want absent", got)
	}
	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := metric(job, "drizzle_ledger_holds_active"); got != "0" {
		t.Fatalf("no holds: gauge = %s, want 0", got)
	}

	var aliceID string
	if err := d.Owner.QueryRow(ctx, `select id::text from accounts where code = 'customer:alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	expires := timestamppb.New(time.Now().Add(time.Hour))
	for _, id := range []string{"a", "b", "c"} {
		if _, err := svc.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{IdempotencyKey: "p-" + id, AccountId: aliceID, LifecycleId: id, Amount: usd(100), ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{IdempotencyKey: "r-a", LifecycleId: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := metric(job, "drizzle_ledger_holds_active"); got != "2" {
		t.Fatalf("three placed, one released: gauge = %s, want 2", got)
	}
}

func TestSampler_CountsOverdrawnCustomerAccountsOnly(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d) // customer:alice holds 500
	svc := service.New(d.App)
	job := invariantjob.New(d.App, time.Minute)
	ctx := context.Background()

	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := metric(job, "drizzle_ledger_overdrawn_accounts"); got != "0" {
		t.Fatalf("funded customer: gauge = %s, want 0", got)
	}

	// A system account below zero is not a customer overdraft: the owner role skips the posting rules.
	if _, err := d.Owner.Exec(ctx, `update balances set posted_minor = -50 where account_id = (select id from accounts where code = 'suspense')`); err != nil {
		t.Fatal(err)
	}
	// Clearing may debit a customer past what the account holds: 500 - 700 = -200 available.
	_, err := svc.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: "clear", Type: "clearing", BusinessDate: "2026-12-04",
		Entries: []*ledgerv1.Entry{
			{AccountCode: "customer:alice", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 700},
			{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 700},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := job.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := metric(job, "drizzle_ledger_overdrawn_accounts"); got != "1" {
		t.Fatalf("one overdrawn customer and one negative system account: gauge = %s, want 1", got)
	}
}
