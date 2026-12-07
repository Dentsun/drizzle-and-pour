package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The crash hook writes its marker before it exits, so the restarted process finds it and does not exit again.
func TestCrashOnce_ExitsOnceThenNever(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "crashed")
	exits := 0
	hook := crashOnce(marker, func(int) { exits++ })

	hook("settlement:2026-12-06")
	if exits != 1 {
		t.Fatalf("%d exits, want 1", exits)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("no marker after the crash: %v", err)
	}
	crashOnce(marker, func(int) { exits++ })("settlement:2026-12-07")
	if exits != 1 {
		t.Fatalf("%d exits after a restart with the marker in place, want still 1", exits)
	}
}
