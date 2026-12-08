// Package crashpoint is the chaos tests' hook: a service configured with a crash point exits once when it reaches it,
// and a marker file stops it firing again after the test restarts the process with the same configuration.
package crashpoint

import (
	"fmt"
	"log/slog"
	"os"
)

// ExitCode is what a process exits with at its crash point, so a chaos test can tell the crash from any other exit.
const ExitCode = 3

// Load reads <prefix>_CRASH_POINT and <prefix>_CRASH_MARKER. An empty point is off; a point other than known is
// refused, and a set point needs the marker, the file whose existence stops it firing twice.
func Load(prefix, known string) (point, marker string, err error) {
	point, marker = os.Getenv(prefix+"_CRASH_POINT"), os.Getenv(prefix+"_CRASH_MARKER")
	switch {
	case point != "" && point != known:
		return "", "", fmt.Errorf("%s_CRASH_POINT must be empty or %s", prefix, known)
	case point != "" && marker == "":
		return "", "", fmt.Errorf("%s_CRASH_POINT needs %s_CRASH_MARKER, the file that stops it firing twice", prefix, prefix)
	}
	return point, marker, nil
}

// Once returns the hook for point: unless marker exists, it creates it holding key and calls exit with ExitCode, so a
// restarted process with the same configuration runs on. A marker that cannot be written means no crash, never a loop.
func Once(point, marker string, exit func(int)) func(key string) {
	return func(key string) {
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // a path the operator set for the test
		if err != nil {
			return
		}
		_, _ = f.WriteString(key + "\n")
		_ = f.Close()
		slog.Error("crash point reached, exiting", "crash_point", point, "key", key)
		exit(ExitCode)
	}
}
