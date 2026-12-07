package metrics

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var treasury = common.HexToAddress("0x00000000000000000000000000000000000000aa")

type fakeChain struct {
	head    uint64
	usdc    int64
	usdcErr error
	eth     *big.Int
	ethErr  error
	asked   uint64
}

func (f *fakeChain) Head(context.Context) (uint64, error) { return f.head, nil }

func (f *fakeChain) TokenBalance(_ context.Context, owner common.Address, block uint64) (int64, error) {
	if owner != treasury {
		return 0, errors.New("asked for another address")
	}
	f.asked = block
	return f.usdc, f.usdcErr
}

func (f *fakeChain) BalanceAt(_ context.Context, owner common.Address, block *big.Int) (*big.Int, error) {
	if owner != treasury || block != nil {
		return nil, errors.New("want the treasury at the newest block")
	}
	return f.eth, f.ethErr
}

func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

// balances collects drizzle_treasury_balance_base into asset -> value.
func balances(t *testing.T, reader *sdkmetric.ManualReader) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	m, ok := collect(t, reader)["drizzle_treasury_balance_base"]
	if !ok {
		return out
	}
	for _, dp := range m.Data.(metricdata.Gauge[float64]).DataPoints {
		asset, _ := dp.Attributes.Value("asset")
		out[asset.AsString()] = dp.Value
	}
	return out
}

func register(t *testing.T, c *fakeChain) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	if err := RegisterBalances(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), c, c, treasury); err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestMetrics_TreasuryBalanceExported(t *testing.T) {
	// 10,000 ETH is Anvil's default account balance and does not fit int64 in wei.
	tenThousandEth, _ := new(big.Int).SetString("10000000000000000000000", 10)
	c := &fakeChain{head: 42, usdc: 50_000_000, eth: tenThousandEth}
	got := balances(t, register(t, c))
	if got["usdc"] != 50_000_000 {
		t.Errorf("usdc = %v, want 50000000 base units", got["usdc"])
	}
	if got["eth"] != 1e22 {
		t.Errorf("eth = %v, want 1e22 wei", got["eth"])
	}
	if c.asked != 42 {
		t.Errorf("usdc read at block %d, want the head, 42", c.asked)
	}
}

func TestMetrics_TreasuryBalance_AssetThatCannotBeReadIsAbsent(t *testing.T) {
	c := &fakeChain{head: 1, usdcErr: errors.New("rpc down"), eth: big.NewInt(7)}
	got := balances(t, register(t, c))
	if _, ok := got["usdc"]; ok {
		t.Error("usdc is reported although its read failed; a zero would raise a false low-liquidity alert")
	}
	if got["eth"] != 7 {
		t.Errorf("eth = %v, want 7: one failed read must not hide the other asset", got["eth"])
	}
}

func TestMetrics_UnverifiedCounter_StartsAtZeroAndCountsEach(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	hook, err := RegisterUnverified(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	value := func() int64 {
		m, ok := collect(t, reader)["drizzle_transfers_unverified_total"]
		if !ok {
			t.Fatal("drizzle_transfers_unverified_total is not exported")
		}
		return m.Data.(metricdata.Sum[int64]).DataPoints[0].Value
	}
	// A series that appears at 1 has no earlier sample, so increase() over it is 0 and the first alert would be missed.
	if v := value(); v != 0 {
		t.Fatalf("before any transfer ended unverified: %d, want a series at 0", v)
	}
	hook()
	hook()
	if v := value(); v != 2 {
		t.Fatalf("after two: %d, want 2", v)
	}
}
