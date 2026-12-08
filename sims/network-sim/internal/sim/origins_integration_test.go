//go:build integration

package sim_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/config"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

func TestConfig_MerchantOrigins_ParsedAndSeeded(t *testing.T) {
	t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS", "")
	cfg, err := config.Load()
	if err != nil || !slices.Equal(cfg.MerchantOrigins["SHOP30000000001"], []string{"http://localhost:8082"}) || len(cfg.MerchantOrigins) != 1 {
		t.Fatalf("default: %v %v, want Shop3's local origin only", cfg.MerchantOrigins, err)
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS", "SHOP30000000001=http://localhost:8082, SHOP30000000001=https://shop3.example,SIMGROCER000001=http://localhost:9000")
	if cfg, err = config.Load(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.MerchantOrigins["SHOP30000000001"]; !slices.Equal(got, []string{"http://localhost:8082", "https://shop3.example"}) {
		t.Fatalf("a repeated merchant collects its origins, got %v", got)
	}

	db := networksimtest.New(t)
	pool := db.AppPool(2)
	ctx := context.Background()
	// A merchant left out of the variable loses the origins an earlier start gave it.
	if err := sim.SetMerchantOrigins(ctx, pool, map[string][]string{"SIMCOFFEE000001": {"http://old.example"}}); err != nil {
		t.Fatal(err)
	}
	if err := sim.SetMerchantOrigins(ctx, pool, cfg.MerchantOrigins); err != nil {
		t.Fatal(err)
	}
	for merchant, want := range map[string][]string{
		"SHOP30000000001": {"http://localhost:8082", "https://shop3.example"},
		"SIMGROCER000001": {"http://localhost:9000"},
		"SIMCOFFEE000001": {},
	} {
		var got []string
		if err := db.Owner.QueryRow(ctx, "select allowed_origins from merchants where merchant_id = $1", merchant).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s allowed_origins = %v, want %v", merchant, got, want)
		}
	}
	if err := sim.SetMerchantOrigins(ctx, pool, map[string][]string{"NOSUCHMERCHANT": {"http://localhost:8082"}}); err == nil {
		t.Error("an unknown merchant was accepted")
	}
}
