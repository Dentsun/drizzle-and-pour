//go:build integration

package pg_test

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

func startPostgres(t *testing.T) (*tcpostgres.PostgresContainer, pg.Config) {
	t.Helper()
	ctr, cfg, err := pgtest.Start(context.Background(), "ledger")
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	return ctr, cfg
}

func TestPoolConnectsAndIsHealthy(t *testing.T) {
	_, cfg := startPostgres(t)
	ctx := context.Background()
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if err := pg.Healthy(ctx, pool); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	var one int
	if err := pool.QueryRow(ctx, "select 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("select 1: %d, %v", one, err)
	}
}

func TestHealthyFailsWhenServerStops(t *testing.T) {
	ctr, cfg := startPostgres(t)
	ctx := context.Background()
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pg.Healthy(ctx, pool); err != nil {
		t.Fatalf("Healthy before stop: %v", err)
	}

	stopTimeout := 5 * time.Second
	if err := ctr.Stop(ctx, &stopTimeout); err != nil {
		t.Fatal(err)
	}

	if err := pg.Healthy(ctx, pool); err == nil {
		t.Fatal("Healthy returned nil with the server stopped")
	}
}
