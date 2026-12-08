package config

import (
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	for _, v := range []string{
		"DRIZZLE_POUR_ADDR", "DRIZZLE_POUR_PG_USER", "DRIZZLE_POUR_PG_PASSWORD", "DRIZZLE_POUR_PG_DATABASE",
		"DRIZZLE_TEMPORAL_TARGET", "DRIZZLE_NETWORK_SIM_URL", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_POLICY_TARGET",
		"DRIZZLE_POUR_TREASURY_TARGET", "DRIZZLE_POUR_RECON_TARGET", "DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT", "DRIZZLE_POUR_CLOSE_SCHEDULE",
		"DRIZZLE_POUR_CRASH_POINT", "DRIZZLE_POUR_CRASH_MARKER", "DRIZZLE_POUR_CRASH_AFTER",
		"DRIZZLE_OPS_USER", "DRIZZLE_OPS_PASSWORD", "DRIZZLE_OPS_AUTH_REQUIRED",
	} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9121" || cfg.PG.User != "pour_app" || cfg.PG.Password != "pour_app" || cfg.PG.Database != "pour" ||
		cfg.TemporalTarget != "localhost:7233" || cfg.NetworkSimURL != "http://127.0.0.1:8091" ||
		cfg.LedgerTarget != "localhost:9101" || cfg.PolicyTarget != "localhost:9111" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.TreasuryTarget != "localhost:9131" || cfg.ReconTarget != "localhost:9151" ||
		cfg.NetworkConfirmTimeout != 10*time.Minute || cfg.CloseSchedule != "" {
		t.Fatalf("settlement defaults: treasury %q, recon %q, confirm timeout %s, schedule %q",
			cfg.TreasuryTarget, cfg.ReconTarget, cfg.NetworkConfirmTimeout, cfg.CloseSchedule)
	}
	if len(cfg.PANKey) != pan.MinKeyBytes {
		t.Fatalf("PANKey is %d bytes, want %d", len(cfg.PANKey), pan.MinKeyBytes)
	}
}

func TestLoad_BadConfirmTimeout(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT", "ten minutes")
	if _, err := Load(); err == nil {
		t.Fatal("a confirm timeout that is not a duration was accepted")
	}
}

func TestLoad_PANKeyRequired(t *testing.T) {
	for _, v := range []string{"", strings.Repeat("p", pan.MinKeyBytes-1)} {
		t.Setenv("DRIZZLE_PAN_HMAC_KEY", v)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte card number key was accepted", len(v))
		}
	}
}

// The crash point is a chaos-test hook: off when empty, refused when unknown, without its marker or with a count that
// is not a non-negative number, so a typo never starts a pour that crashes, nor one that silently does not.
func TestCrashHook_PourOffUnlessConfigured(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_POUR_CRASH_POINT", "")
	t.Setenv("DRIZZLE_POUR_CRASH_MARKER", "")
	t.Setenv("DRIZZLE_POUR_CRASH_AFTER", "")
	got, err := Load()
	if err != nil || got.CrashPoint != "" || got.CrashMarker != "" || got.CrashAfter != 0 {
		t.Fatalf("crash point %q marker %q after %d err %v, want off by default", got.CrashPoint, got.CrashMarker, got.CrashAfter, err)
	}

	t.Setenv("DRIZZLE_POUR_CRASH_POINT", "after_commit")
	t.Setenv("DRIZZLE_POUR_CRASH_MARKER", "/tmp/pour-crashed")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown crash point was accepted")
	}

	t.Setenv("DRIZZLE_POUR_CRASH_POINT", CrashMidClearingFile)
	if got, err = Load(); err != nil || got.CrashPoint != "mid_clearing_file" || got.CrashMarker != "/tmp/pour-crashed" || got.CrashAfter != 0 {
		t.Fatalf("crash point %q marker %q after %d err %v, want mid_clearing_file, the marker and half the file", got.CrashPoint, got.CrashMarker, got.CrashAfter, err)
	}
	t.Setenv("DRIZZLE_POUR_CRASH_AFTER", "2")
	if got, err = Load(); err != nil || got.CrashAfter != 2 {
		t.Fatalf("crash after %d err %v, want 2", got.CrashAfter, err)
	}
	for _, bad := range []string{"-1", "half", "1.5"} {
		t.Setenv("DRIZZLE_POUR_CRASH_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("DRIZZLE_POUR_CRASH_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_POUR_CRASH_AFTER", "")
	t.Setenv("DRIZZLE_POUR_CRASH_MARKER", "")
	if _, err := Load(); err == nil {
		t.Fatal("a crash point without a marker was accepted")
	}
}

func TestOpsAuth_RequiredButUnset_RefusesToStart(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_OPS_USER", "")
	t.Setenv("DRIZZLE_OPS_PASSWORD", "")
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "1")
	if _, err := Load(); err == nil {
		t.Fatal("ops auth required with no password, and pour would start")
	}
}

// Retention defaults to ADR 0114's windows; a zero or malformed value is refused.
func TestLoad_PruneRetention(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PruneOutboxAfter != 168*time.Hour {
		t.Errorf("PruneOutboxAfter = %v, want 168h", cfg.PruneOutboxAfter)
	}
	t.Setenv("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneOutboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER=48h: %v, %v", cfg.PruneOutboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER", "")
}
