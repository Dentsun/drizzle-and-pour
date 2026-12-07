package service_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
)

var treasury = common.HexToAddress("0x00000000000000000000000000000000000000aa")

// stubChain answers Head and TokenBalance; any other call panics on the nil embedded Adapter.
type stubChain struct {
	chain.Adapter
	head      uint64
	balance   int64
	err       error
	readOwner common.Address
	readBlock uint64
}

func (s *stubChain) Head(context.Context) (uint64, error) { return s.head, s.err }

func (s *stubChain) TokenBalance(_ context.Context, owner common.Address, block uint64) (int64, error) {
	s.readOwner, s.readBlock = owner, block
	return s.balance, nil
}

func newService(c chain.Adapter) *service.Service {
	return service.New(nil, c, nil, service.Options{
		TaskQueue: "q", Treasury: treasury, Confirmations: 10, BufferMinor: 5000, Clock: clock.System(),
	})
}

func ensure(t *testing.T, c *stubChain, net int64) *treasuryv1.EnsureLiquidityResponse {
	t.Helper()
	resp, err := newService(c).EnsureLiquidity(context.Background(), &treasuryv1.EnsureLiquidityRequest{IntentKey: "liq:2026-12-05", NetMinor: net})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestEnsureLiquidity_ShortfallIncludesBuffer(t *testing.T) {
	resp := ensure(t, &stubChain{head: 100, balance: 20_000 * 10_000}, 20_000)
	if resp.GetReady() || resp.GetBalanceMinor() != 20_000 || resp.GetShortfallMinor() != 5000 {
		t.Fatalf("got %+v, want not ready, balance 20000, shortfall 5000 (the buffer)", resp)
	}
}

func TestEnsureLiquidity_ExactlyEnough_Ready(t *testing.T) {
	resp := ensure(t, &stubChain{head: 100, balance: 25_000 * 10_000}, 20_000)
	if !resp.GetReady() || resp.GetShortfallMinor() != 0 {
		t.Fatalf("got %+v, want ready with no shortfall", resp)
	}
}

func TestEnsureLiquidity_ReadsNewestConfirmedBlock(t *testing.T) {
	c := &stubChain{head: 100}
	ensure(t, c, 0)
	if c.readBlock != 91 || c.readOwner != treasury {
		t.Fatalf("read %s at block %d, want treasury at 91 (head 100, 10 confirmations)", c.readOwner, c.readBlock)
	}
	c = &stubChain{head: 3}
	ensure(t, c, 0)
	if c.readBlock != 0 {
		t.Fatalf("read block %d on a 3-block chain, want 0", c.readBlock)
	}
}

func TestEnsureLiquidity_DropsDust(t *testing.T) {
	resp := ensure(t, &stubChain{head: 100, balance: 25_000*10_000 - 1}, 20_000)
	if resp.GetReady() || resp.GetBalanceMinor() != 24_999 || resp.GetShortfallMinor() != 1 {
		t.Fatalf("got %+v, want balance 24999 (dust dropped), shortfall 1", resp)
	}
}

func TestEnsureLiquidity_BadInput_InvalidArgument(t *testing.T) {
	s := newService(&stubChain{head: 100})
	for _, req := range []*treasuryv1.EnsureLiquidityRequest{
		{IntentKey: "liq:2026-12-05", NetMinor: -1},
		{IntentKey: "settlement:2026-12-05", NetMinor: 1},
		{IntentKey: "liq:2026-12-32", NetMinor: 1},
		{IntentKey: "", NetMinor: 1},
		{IntentKey: "liq:2026-12-05", NetMinor: math.MaxInt64 - 4999}, // + the 5000 buffer wraps negative
	} {
		if _, err := s.EnsureLiquidity(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%+v: %v, want InvalidArgument", req, err)
		}
	}
	_, err := newService(&stubChain{err: errors.New("dial tcp: refused")}).EnsureLiquidity(context.Background(),
		&treasuryv1.EnsureLiquidityRequest{IntentKey: "liq:2026-12-05", NetMinor: 1})
	if status.Code(err) != codes.Unavailable {
		t.Errorf("chain down: %v, want Unavailable", err)
	}
}

// With the ramp off (the default) a short answer is today's: no order, and no database read (the pool is nil).
func TestRamp_Off_NoOrderNoDB(t *testing.T) {
	resp := ensure(t, &stubChain{head: 100, balance: 20_000 * 10_000}, 20_000)
	if resp.GetReady() || resp.GetShortfallMinor() != 5000 || resp.GetRampStatus() != "none" || resp.GetRampOrderKey() != "" {
		t.Fatalf("got %+v, want short by the buffer with ramp_status none and no order key", resp)
	}
}

func TestSendSettlement_BadInput_InvalidArgument(t *testing.T) {
	s := newService(nil) // nil pool and chain: validation must fail before either is used
	to := "0x00000000000000000000000000000000000000bb"
	for _, req := range []*treasuryv1.SendSettlementRequest{
		{IntentKey: "liq:2026-12-05", ToAddress: to, AmountMinor: 1},
		{IntentKey: "settlement:2026-02-30", ToAddress: to, AmountMinor: 1},
		{IntentKey: "settlement:20261205", ToAddress: to, AmountMinor: 1},
		{IntentKey: "settlement:2026-12-05", ToAddress: "0x123", AmountMinor: 1},
		{IntentKey: "settlement:2026-12-05", ToAddress: "bob", AmountMinor: 1},
		{IntentKey: "settlement:2026-12-05", ToAddress: to, AmountMinor: 0},
		{IntentKey: "settlement:2026-12-05", ToAddress: to, AmountMinor: -5},
		{IntentKey: "settlement:2026-12-05", ToAddress: to, AmountMinor: 1_844_674_407_370_956}, // ×10_000 wraps to +8384
		{IntentKey: "settlement:2026-12-05", ToAddress: to, AmountMinor: math.MaxInt64/usdc.BaseUnitsPerCent + 1},
	} {
		if _, err := s.SendSettlement(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%+v: %v, want InvalidArgument", req, err)
		}
	}
}

func TestGetDepositAddress_BadAccountID_InvalidArgument(t *testing.T) {
	s := newService(nil) // nil pool and signer: validation must fail before either is used
	for _, id := range []string{"", "a:b", "a b", "a\tb"} {
		if _, err := s.GetDepositAddress(context.Background(), &treasuryv1.GetDepositAddressRequest{AccountId: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("account_id %q: %v, want InvalidArgument", id, err)
		}
	}
}

func TestGetOnChainBalances_AheadOfChain_InvalidArgument(t *testing.T) {
	s := newService(&stubChain{head: 5}) // nil pool: no database read may happen
	if _, err := s.GetOnChainBalances(context.Background(), &treasuryv1.GetOnChainBalancesRequest{BlockNumber: 6}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("block 6 on a 5-block chain: %v, want InvalidArgument", err)
	}
}
