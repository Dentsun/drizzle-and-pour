//go:build integration

package replay_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/replay"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

// seed builds a ledger in every state the checks look at: funded customers, an active hold with an increment and a
// partial release, a partly captured hold, a captured hold, a reversed hold and an expired one.
func seed(t *testing.T, d *ledgertest.DB) {
	t.Helper()
	ctx := context.Background()
	svc := service.New(d.App)
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	entry := func(code string, dir ledgerv1.Direction, minor int64) *ledgerv1.Entry {
		return &ledgerv1.Entry{AccountCode: code, Direction: dir, AmountMinor: minor}
	}
	usd := func(minor int64) *commonv1.Money { return &commonv1.Money{AmountMinor: minor, Currency: "USD"} }
	expiry := timestamppb.New(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	ids := map[string]string{}
	for _, name := range []string{"alice", "bob"} {
		code := "customer:" + name
		resp, err := svc.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: code})
		must(resp, err)
		ids[name] = resp.Account.Id
		must(svc.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
			IdempotencyKey: "fund-" + name, Type: "deposit_usdc", BusinessDate: "2026-12-04",
			Entries: []*ledgerv1.Entry{entry("deposit_usdc", ledgerv1.Direction_DIRECTION_DEBIT, 10_000), entry(code, ledgerv1.Direction_DIRECTION_CREDIT, 10_000)},
		}))
	}
	place := func(key, lifecycle, account string, minor int64, expires *timestamppb.Timestamp) {
		must(svc.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{IdempotencyKey: key, AccountId: ids[account], LifecycleId: lifecycle, Amount: usd(minor), ExpiresAt: expires}))
	}
	capture := func(key, lifecycle, account string, minor int64, final bool) {
		must(svc.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
			IdempotencyKey: key, LifecycleId: lifecycle, AccountId: ids[account], Amount: usd(minor), Final: final, BusinessDate: "2026-12-04",
		}))
	}
	place("p-active", "active", "alice", 1000, expiry)
	must(svc.IncrementHold(ctx, &ledgerv1.IncrementHoldRequest{IdempotencyKey: "inc-active", LifecycleId: "active", Amount: usd(300)}))
	must(svc.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{IdempotencyKey: "rel-active", LifecycleId: "active", AmountMinor: 100}))

	place("p-partial", "partial", "bob", 2000, expiry)
	capture("c-partial", "partial", "bob", 500, false)

	place("p-done", "done", "bob", 800, expiry)
	capture("c-done", "done", "bob", 700, true)

	place("p-rev", "reversed", "alice", 400, expiry)
	must(svc.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{IdempotencyKey: "rel-rev", LifecycleId: "reversed"}))
	must(svc.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{IdempotencyKey: "tomb", LifecycleId: "tombstone"}))

	place("p-exp", "expired", "alice", 600, timestamppb.New(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)))
	must(svc.ExpireHolds(ctx, &ledgerv1.ExpireHoldsRequest{AsOf: timestamppb.New(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))}))
}

func check(t *testing.T, d *ledgertest.DB) replay.Report {
	t.Helper()
	r, err := replay.Check(context.Background(), d.App)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func kinds(r replay.Report) []string {
	var out []string
	for _, m := range r.Mismatches {
		if !slices.Contains(out, m.Check) {
			out = append(out, m.Check)
		}
	}
	slices.Sort(out)
	return out
}

func TestCheck_CleanLedgerHasNoMismatches(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	if r := check(t, d); !r.OK() {
		t.Fatalf("a clean ledger reported %+v", r.Mismatches)
	}
}

func TestCheck_ReportsEachKindOfCorruption(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{"posted drift", `update balances set posted_minor = posted_minor + 1 where account_id = (select id from accounts where code = 'customer:alice')`,
			[]string{replay.PostedMinor, replay.TrialBalance}},
		{"account held drift", `update balances set held_minor = held_minor + 1 where account_id = (select id from accounts where code = 'customer:alice')`,
			[]string{replay.AccountHeld}},
		{"hold held drift on an active hold", `update holds set held_minor = held_minor + 1 where lifecycle_id = 'active'`,
			[]string{replay.AccountHeld, replay.HoldHeld}},
		{"hold that left active still holds funds", `update holds set held_minor = 5 where lifecycle_id = 'reversed'`,
			[]string{replay.HoldHeld}},
		{"captured amount drift", `update holds set captured_minor = captured_minor + 5 where lifecycle_id = 'partial'`,
			[]string{replay.HoldCaptured}},
		{"missing balance row", `delete from balances where account_id = (select id from accounts where code = 'customer:bob')`,
			[]string{replay.MissingBalance, replay.TrialBalance}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ledgertest.New(t)
			seed(t, d)
			if _, err := d.Owner.Exec(context.Background(), c.sql); err != nil {
				t.Fatal(err)
			}
			if got := kinds(check(t, d)); !slices.Equal(got, c.want) {
				t.Fatalf("reported %v, want %v", got, c.want)
			}
		})
	}
}

func TestCheck_ReportsAnUnbalancedTransaction(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	ctx := context.Background()
	// The commit-time trigger refuses this on purpose; replica mode (superuser only) skips it to plant the damage.
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`set local session_replication_role = replica`,
		`insert into transactions (idempotency_key, type, business_date, reference) values ('planted', 'capital', '2026-12-04', '{}')`,
		`insert into entries (transaction_id, account_id, direction, amount_minor)
		 select t.id, a.id, 'D', 7 from transactions t, accounts a where t.idempotency_key = 'planted' and a.code = 'treasury_usdc'`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := kinds(check(t, d)); !slices.Contains(got, replay.UnbalancedTransaction) {
		t.Fatalf("reported %v, want %s among them", got, replay.UnbalancedTransaction)
	}
}

// The job checks while the ledger takes calls. Without one snapshot for all of the check's statements, a commit
// between reading the balances and summing the entries would read as drift.
func TestCheck_NoFalseAlarmUnderConcurrentWrites(t *testing.T) {
	d := ledgertest.New(t)
	seed(t, d)
	svc := service.New(d.App)
	stop := make(chan struct{})
	var writers sync.WaitGroup
	for w := range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = svc.PostTransaction(context.Background(), &ledgerv1.PostTransactionRequest{
					IdempotencyKey: fmt.Sprintf("w-%d-%d", w, n), Type: "deposit_usdc", BusinessDate: "2026-12-04",
					Entries: []*ledgerv1.Entry{
						{AccountCode: "deposit_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 1},
						{AccountCode: "customer:alice", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 1},
					},
				})
			}
		}()
	}
	defer writers.Wait()
	defer close(stop)
	for range 60 {
		if r := check(t, d); !r.OK() {
			t.Fatalf("a check under concurrent writes reported %v", r.Mismatches[0])
		}
	}
}
