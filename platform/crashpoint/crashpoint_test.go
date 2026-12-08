package crashpoint

import (
	"os"
	"path/filepath"
	"testing"
)

// The hook writes its marker before it exits, so the restarted process finds it and does not exit again.
func TestOnce_ExitsOnceThenNever(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "crashed")
	var codes []int
	exit := func(code int) { codes = append(codes, code) }

	Once("after_submit", marker, exit)("settlement:2026-12-06")
	if len(codes) != 1 || codes[0] != ExitCode {
		t.Fatalf("exits %v, want one with code %d", codes, ExitCode)
	}
	got, err := os.ReadFile(marker) //nolint:gosec // the test's own temporary file
	if err != nil || string(got) != "settlement:2026-12-06\n" {
		t.Fatalf("marker %q (%v), want the key that fired it", got, err)
	}
	Once("after_submit", marker, exit)("settlement:2026-12-07")
	if len(codes) != 1 {
		t.Fatalf("%d exits after a restart with the marker in place, want still 1", len(codes))
	}
}

// A marker that cannot be written means no crash, never a crash loop.
func TestOnce_UnwritableMarker_NoExit(t *testing.T) {
	exits := 0
	Once("after_submit", filepath.Join(t.TempDir(), "no-such-dir", "crashed"), func(int) { exits++ })("k")
	if exits != 0 {
		t.Fatalf("%d exits with an unwritable marker, want 0", exits)
	}
}

// The point is off unless set, only a known point is accepted, and a set point needs a marker so it fires once.
func TestLoad_OffByDefault_UnknownAndMarkerlessRefused(t *testing.T) {
	t.Setenv("DRIZZLE_X_CRASH_POINT", "")
	t.Setenv("DRIZZLE_X_CRASH_MARKER", "")
	if point, marker, err := Load("DRIZZLE_X", "after_commit"); err != nil || point != "" || marker != "" {
		t.Fatalf("point %q marker %q err %v, want both off by default", point, marker, err)
	}

	t.Setenv("DRIZZLE_X_CRASH_POINT", "after_commit")
	if _, _, err := Load("DRIZZLE_X", "after_commit"); err == nil {
		t.Fatal("a point without a marker was accepted")
	}
	t.Setenv("DRIZZLE_X_CRASH_MARKER", "/tmp/crashed")
	if point, marker, err := Load("DRIZZLE_X", "after_commit"); err != nil || point != "after_commit" || marker != "/tmp/crashed" {
		t.Fatalf("point %q marker %q err %v, want after_commit and the marker", point, marker, err)
	}

	t.Setenv("DRIZZLE_X_CRASH_POINT", "before_commit")
	if _, _, err := Load("DRIZZLE_X", "after_commit"); err == nil {
		t.Fatal("an unknown crash point was accepted")
	}
}
