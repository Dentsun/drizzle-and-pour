// Package metrics exports the treasury figures the Grafana dashboards and alerts read. Names carry no unit option, so the
// Collector keeps them as written (a counter keeps its _total).
package metrics

import (
	"context"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const readTimeout = 2 * time.Second

// Chain is the token side of the node: the newest block, and an owner's token balance after a block.
type Chain interface {
	Head(ctx context.Context) (uint64, error)
	TokenBalance(ctx context.Context, owner common.Address, block uint64) (int64, error)
}

// Ether is the native side of the node; *ethclient.Client satisfies it. A nil block is the newest one.
type Ether interface {
	BalanceAt(ctx context.Context, account common.Address, block *big.Int) (*big.Int, error)
}

// RegisterBalances exports drizzle_treasury_balance_base{asset="usdc"|"eth"}: the treasury address's USDC in token base
// units and its ETH in wei, both at the newest block. The gauge is a float64 only because wei overflow int64 above
// about 9.2 ETH (Anvil's accounts hold 10,000); every alert threshold is far below the range where float64 stops being
// exact. An asset whose read fails is left out of that collection, never reported as zero, so a node outage is not a
// low-liquidity alert.
func RegisterBalances(meter metric.Meter, c Chain, eth Ether, treasury common.Address) error {
	_, err := meter.Float64ObservableGauge("drizzle_treasury_balance_base",
		metric.WithDescription("Treasury balance at the newest block: USDC in base units (6 decimals), ETH in wei."),
		metric.WithFloat64Callback(func(ctx context.Context, o metric.Float64Observer) error {
			ctx, cancel := context.WithTimeout(ctx, readTimeout)
			defer cancel()
			if head, err := c.Head(ctx); err != nil {
				slog.Warn("treasury balance metric: head", "err", err)
			} else if base, err := c.TokenBalance(ctx, treasury, head); err != nil {
				slog.Warn("treasury balance metric: usdc", "err", err)
			} else {
				o.Observe(float64(base), metric.WithAttributes(attribute.String("asset", "usdc")))
			}
			if wei, err := eth.BalanceAt(ctx, treasury, nil); err != nil {
				slog.Warn("treasury balance metric: eth", "err", err)
			} else {
				f, _ := new(big.Float).SetInt(wei).Float64()
				o.Observe(f, metric.WithAttributes(attribute.String("asset", "eth")))
			}
			return nil
		}))
	return err
}

// RegisterUnverified exports drizzle_transfers_unverified_total and returns the hook that counts one transfer. The
// series starts at 0 so that increase() sees the first one.
func RegisterUnverified(meter metric.Meter) (func(), error) {
	c, err := meter.Int64Counter("drizzle_transfers_unverified_total",
		metric.WithDescription("Transfers that ended unverified: treasury could not check their result."))
	if err != nil {
		return nil, err
	}
	c.Add(context.Background(), 0)
	return func() { c.Add(context.Background(), 1) }, nil
}
