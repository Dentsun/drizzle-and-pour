//go:build integration

package service_test

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func depositService(e *treasurytest.Env, signer signerv1.SignerServiceClient) *service.Service {
	return service.New(e.DB.AppPool(2), e.Chain, &treasurytest.FakeStarter{}, service.Options{
		TaskQueue: transfer.TaskQueue, Treasury: e.Treasury, Token: e.Anvil.Token, Confirmations: 10, BufferMinor: 5000,
		Clock: e.Clock, Signer: signer,
	})
}

func depositAddress(s *service.Service, id string) (string, error) {
	resp, err := s.GetDepositAddress(context.Background(), &treasuryv1.GetDepositAddressRequest{AccountId: id})
	if err != nil {
		return "", err
	}
	return resp.GetAccountId() + "|" + resp.GetAddress() + "|" + resp.GetLedgerAccountCode(), nil
}

// requireOneAddress checks one row for the account, with the signer's "dep:<id>" key as its address.
func requireOneAddress(t *testing.T, e *treasurytest.Env, s *service.Service, id string) {
	t.Helper()
	var rows int
	if err := e.DB.Owner.QueryRow(context.Background(), `select count(*) from deposit_addresses`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	key, err := e.Signer.GetAddress(context.Background(), &signerv1.GetAddressRequest{Label: "dep:" + id})
	if err != nil {
		t.Fatal(err)
	}
	got, err := depositAddress(s, id)
	if want := id + "|" + key.GetKey().GetAddress() + "|customer:" + id; err != nil || got != want || rows != 1 {
		t.Fatalf("%d rows, answer %q (%v); want 1 row and %q", rows, got, err, want)
	}
	if key.GetKey().GetPurpose() != signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT {
		t.Fatalf("key purpose %v, want DEPOSIT", key.GetKey().GetPurpose())
	}
}

func TestGetDepositAddress_Duplicate(t *testing.T) {
	e := treasurytest.Start(t)
	s := depositService(e, e.Signer)
	idempotencytest.Duplicate(t, func() (string, error) { return depositAddress(s, "acct-1") })
	requireOneAddress(t, e, s, "acct-1")
}

func TestGetDepositAddress_Concurrent(t *testing.T) {
	e := treasurytest.Start(t)
	s := depositService(e, e.Signer)
	idempotencytest.Concurrent(t, 8, func() (string, error) { return depositAddress(s, "acct-1") })
	requireOneAddress(t, e, s, "acct-1")
}

// downSigner answers every call Unavailable, like a signer that cannot be reached.
type downSigner struct{ signerv1.SignerServiceClient }

func (downSigner) CreateKey(context.Context, *signerv1.CreateKeyRequest, ...grpc.CallOption) (*signerv1.CreateKeyResponse, error) {
	return nil, status.Error(codes.Unavailable, "connection refused")
}

func TestGetDepositAddress_SignerUnavailable_Unavailable(t *testing.T) {
	e := treasurytest.Start(t)
	if _, err := depositAddress(depositService(e, downSigner{}), "acct-1"); status.Code(err) != codes.Unavailable {
		t.Fatalf("signer down: %v, want Unavailable", err)
	}
	var rows int
	if err := e.DB.Owner.QueryRow(context.Background(), `select count(*) from deposit_addresses`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows (%v), want none stored", rows, err)
	}
}

func TestGetOnChainBalances_CountsDustAndPending(t *testing.T) {
	ctx := context.Background()
	e := treasurytest.Start(t)
	s := depositService(e, e.Signer)
	scan := e.Scanner(&treasurytest.FakeStarter{})
	tick := func() {
		t.Helper()
		if err := scan.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	for _, id := range []string{"swept", "dust", "pending"} {
		e.Ledger.AddAccount("customer:" + id)
	}

	// Credited and swept: 10.004999 USDC, 4999 base units of dust.
	sweptAddr := e.DepositAddress(t, "swept")
	sweptTx := e.Deposit(t, sweptAddr, 10_004_999)
	e.Anvil.Mine(9)
	tick()
	d := e.DepositOf(t, sweptTx)
	ref := sweep.Ref(d.TxHash, d.LogIndex)
	acts := e.Sweeps()
	if _, err := acts.PrepareSweep(ctx, ref); err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, sweep.IntentKey(ref), 1)
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, sweep.IntentKey(ref))
	if err := acts.FinishSweep(ctx, ref); err != nil {
		t.Fatal(err)
	}

	// Under one cent: dust, never posted.
	e.Deposit(t, e.DepositAddress(t, "dust"), 4_000)
	e.Anvil.Mine(9)
	tick() // also records the sweep's own leg to treasury

	// A settlement mined and not yet confirmed, and a deposit detected and not yet credited, in the same block.
	settlement := "settlement:2026-12-05"
	e.Settle(t, settlement, recipient(t), 100)
	e.SignAndSubmit(t, settlement, 1)
	pendingTx := e.Deposit(t, e.DepositAddress(t, "pending"), 2_500_000)
	if _, err := e.Acts.Await(ctx, settlement); err == nil {
		t.Fatal("a settlement with one confirmation is final")
	}
	tick()
	e.Anvil.Mine(9)

	var legs int
	for _, r := range e.Deposits(t) {
		if r.Kind != "sweep" {
			continue
		}
		legs++
		if r.Sender != sweptAddr.Hex() || r.Address != e.Treasury.Hex() || r.Status != "confirmed" || r.CreditedMinor != 0 || r.DustBase != 0 {
			t.Fatalf("sweep leg %+v, want confirmed from the deposit address to treasury with nothing credited", r)
		}
	}
	if posts := e.Ledger.Posts(); legs != 1 || len(posts) != 2 {
		t.Fatalf("%d sweep legs and %d postings, want 1 leg recorded and only the dep: and sweep: postings", legs, len(posts))
	}

	resp, err := s.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	head, err := e.Chain.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := transfer.ConfirmedHeight(head, 10); resp.GetBlockNumber() != want {
		t.Fatalf("block_number 0 read block %d, want the confirmed height %d", resp.GetBlockNumber(), want)
	}
	header, err := e.Chain.BlockHeader(ctx, resp.GetBlockNumber())
	if err != nil || resp.GetBlockHash() != header.Hash().Hex() || resp.GetTreasuryAddress() != e.Treasury.Hex() {
		t.Fatalf("block hash %s and treasury %s, want %s and %s", resp.GetBlockHash(), resp.GetTreasuryAddress(), header.Hash().Hex(), e.Treasury.Hex())
	}
	if resp.GetDustBase() != 4999+4000 {
		t.Fatalf("dust %d, want 8999: the swept deposit's 4999 and the whole 4000 under a cent", resp.GetDustBase())
	}
	pending := map[string]*treasuryv1.Pending{}
	for _, p := range resp.GetPending() {
		pending[p.GetRef()] = p
	}
	pd := e.DepositOf(t, pendingTx)
	pendingRef := sweep.Ref(pd.TxHash, pd.LogIndex)
	if len(pending) != 2 || pending[pendingRef].GetKind() != "deposit" || pending[pendingRef].GetAmountBase() != 2_500_000 ||
		pending[settlement].GetKind() != "settlement" || pending[settlement].GetAmountBase() != usdc.BaseFromCents(100) {
		t.Fatalf("pending %v, want the detected deposit and the unconfirmed settlement only (no sweep leg)", resp.GetPending())
	}

	// Recon's asset check: (treasury_usdc + deposit_usdc)*10_000 + dust against the chain, the gap explained by pending.
	// StartCents was minted to treasury before the scanner's cursor was seeded, so it is opening capital here.
	ledger := (treasurytest.StartCents+e.Ledger.Net("treasury_usdc")+e.Ledger.Net("deposit_usdc"))*usdc.BaseUnitsPerCent + resp.GetDustBase()
	chainBase := resp.GetTreasuryBase() + resp.GetDepositAddressesBase()
	var inFlight int64
	for _, p := range resp.GetPending() {
		switch p.GetKind() {
		case "deposit":
			inFlight += p.GetAmountBase()
		case "settlement":
			inFlight -= p.GetAmountBase()
		}
	}
	if chainBase-ledger != inFlight {
		t.Fatalf("chain %d - ledger %d = %d, want the in-flight %d", chainBase, ledger, chainBase-ledger, inFlight)
	}

	if _, err := s.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{BlockNumber: head + 1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a block ahead of the chain: %v, want InvalidArgument", err)
	}
}
