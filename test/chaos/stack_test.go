//go:build chaos

package chaos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// startCrashing starts the host-process stack with <prefix>_CRASH_POINT set to point and a fresh marker file, and
// returns the stack and the marker's path. Every host process inherits the variables; only the service named by prefix
// reads them. It skips in external mode (the harness must own the process it kills) and when the infrastructure is down
// outside CI.
func startCrashing(t *testing.T, prefix, point string) (*harness.Stack, string) {
	t.Helper()
	if os.Getenv(harness.ExternalEnv) == "1" {
		t.Skip("host mode only: the harness must own the process to kill and restart it")
	}
	marker := filepath.Join(t.TempDir(), "crashed")
	t.Setenv(prefix+"_CRASH_POINT", point)
	t.Setenv(prefix+"_CRASH_MARKER", marker)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := harness.Start(ctx)
	cancel()
	switch {
	case errors.Is(err, harness.ErrInfraDown) && os.Getenv("CI") == "":
		t.Skip(err)
	case err != nil:
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	t.Cleanup(func() {
		if t.Failed() {
			s.Dump(os.Stderr)
		}
	})
	return s, marker
}
