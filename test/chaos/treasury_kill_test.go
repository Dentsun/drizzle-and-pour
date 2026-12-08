//go:build chaos

// Package chaos kills a service at the worst moment and checks the money still moves exactly once. It runs the services
// as host processes through the end-to-end harness, which must own the process it kills, so it needs the stack of
// make test-e2e's host mode; make test-chaos starts it. Run it on a fresh stack (see make/chaos.mk).
package chaos

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	coffeeShop  = "SIMCOFFEE000001"
	purchase    = 2345
	floatCents  = 200_000
	settleAfter = 6 * time.Minute
)

// Treasury is killed right after its settlement transaction reaches the node and before it records it. Restarted with
// the same key, it resumes the transfer from what it stored: the day settles with exactly one Transfer log out of
// treasury, of net*10_000 base units, whose hash is the one treasury and pour name (INV-7). The trial balance is zero
// and recon finds nothing.
func TestChaos_TreasuryKilledAfterSubmit_OneTransfer(t *testing.T) {
	if os.Getenv(harness.ExternalEnv) == "1" {
		t.Skip("host mode only: the harness must own treasury's process to kill and restart it")
	}
	marker := filepath.Join(t.TempDir(), "treasury-crashed")
	// Every host process inherits these; only treasury reads them.
	t.Setenv("DRIZZLE_TREASURY_CRASH_POINT", "after_submit")
	t.Setenv("DRIZZLE_TREASURY_CRASH_MARKER", marker)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := harness.Start(ctx)
	cancel()
	switch {
	case errors.Is(err, harness.ErrInfraDown) && os.Getenv("CI") == "":
		t.Skip(err)
	case err != nil:
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	t.Cleanup(func() {
		if t.Failed() {
			s.Dump(os.Stderr)
		}
	})
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
	err = s.FundTreasury(ctx, floatCents)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	chain := anviltest.Attach(t, s.ChainURL, harness.TokenAddress())
	treasury := s.TreasuryAddress(t)

	cust := s.NewCustomer(t)
	card := s.IssueCard(t, cust)
	s.ProbeUntil(t, card, 450, coffeeShop, "51")
	s.Fund(t, cust, 10000)
	tap := s.Authorize(t, card, purchase, coffeeShop)
	if tap.ResponseCode != "00" {
		t.Fatalf("tap answered %q, want 00", tap.ResponseCode)
	}
	s.Capture(t, tap.LifecycleID, purchase, true)
	from, err := chain.Client.BlockNumber(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
	cut, err := closeday.CutDay(ctx, http.DefaultClient, s.NetworkSimURL, "")
	if err == nil {
		_, err = s.Pour.CloseDay(ctx, &pourv1.CloseDayRequest{BusinessDate: cut.BusinessDate})
	}
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	date := cut.BusinessDate

	code, err := s.WaitExited("treasury", 4*time.Minute)
	if err != nil || code != crashpoint.ExitCode {
		t.Fatalf("treasury: exit %d, %v; want the crash point's exit %d", code, err, crashpoint.ExitCode)
	}
	if fired, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(fired)) != "settlement:"+date { //nolint:gosec // the test's own temporary file
		t.Fatalf("crash marker %q (%v), want settlement:%s", fired, err, date)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
	err = s.Restart(ctx, "treasury")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if again := s.TreasuryAddress(t); again != treasury {
		t.Fatalf("treasury's address after the restart is %s, want the same key's %s", again, treasury)
	}

	harness.Eventually(t, date+" settles after the restart", settleAfter, func() bool {
		return s.Batch(t, date).GetStatus() == "settled"
	})
	batch := s.Batch(t, date)
	if batch.GetNetMinor() != purchase {
		t.Fatalf("net %d, want %d", batch.GetNetMinor(), purchase)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	res, err := s.Treasury.GetTransfer(ctx, &treasuryv1.GetTransferRequest{IntentKey: "settlement:" + date})
	cancel()
	if err != nil {
		t.Fatalf("GetTransfer: %v", err)
	}
	tr := res.GetTransfer()
	if tr.GetStatus() != "confirmed" || tr.GetAmountBase() != usdc.BaseFromCents(purchase) || !strings.EqualFold(tr.GetTxHash(), batch.GetTxHash()) {
		t.Fatalf("transfer %+v (batch tx %s), want confirmed, %d base units, the batch's hash", tr, batch.GetTxHash(), usdc.BaseFromCents(purchase))
	}

	logs, err := chain.Client.FilterLogs(context.Background(), ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), Addresses: []common.Address{chain.Token},
		Topics: [][]common.Hash{{usdc.TransferTopic()}, {common.BytesToHash(treasury.Bytes())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || !strings.EqualFold(logs[0].TxHash.Hex(), tr.GetTxHash()) {
		t.Fatalf("%d Transfer logs out of treasury since block %d, want exactly the settlement %s (INV-7)", len(logs), from, tr.GetTxHash())
	}
	if _, to, base, err := usdc.UnpackTransferLog(logs[0]); err != nil || to != common.HexToAddress(tr.GetTo()) || base != usdc.BaseFromCents(purchase) {
		t.Fatalf("the log pays %d base units to %s (%v), want %d to %s", base, to, err, usdc.BaseFromCents(purchase), tr.GetTo())
	}

	harness.Eventually(t, "network-sim confirms "+date+" was paid", 3*time.Minute, func() bool { return s.NetworkSettlement(t, date).Settled })
	if tb := s.TrialBalance(t); !tb.GetBalanced() {
		t.Error("the trial balance is not zero (INV-2)")
	}
	if run := s.Reconcile(t, date); run.GetExceptionsOpened() != 0 || len(run.GetPending()) != 0 {
		t.Errorf("recon opened %d exceptions with %d items in flight, want none", run.GetExceptionsOpened(), len(run.GetPending()))
	}
	if exs := s.Exceptions(t, date); len(exs) != 0 {
		for _, e := range exs {
			t.Errorf("exception on %s: %s %s %q %s", date, e.GetType(), e.GetStatus(), e.GetRef(), e.GetDetail())
		}
	}
}
