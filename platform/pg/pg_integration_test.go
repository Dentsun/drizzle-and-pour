//go:build integration

package pg_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Keep equal to the image in deploy/compose/compose.postgres.yml.
const image = "postgres:18.7-trixie"

func startPostgres(t *testing.T) (*tcpostgres.PostgresContainer, pg.Config) {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithUsername("drizzle"),
		tcpostgres.WithPassword("drizzle"),
		tcpostgres.WithDatabase("ledger"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port.Port())
	return ctr, pg.Config{Host: host, Port: p, User: "drizzle", Password: "drizzle", Database: "ledger"}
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

	start := time.Now()
	if err := pg.Healthy(ctx, pool); err == nil {
		t.Fatal("Healthy returned nil with the server stopped")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Healthy took %s, want under 3s", took)
	}
}
