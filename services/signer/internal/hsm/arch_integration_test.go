//go:build softhsm && integration

package hsm

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// make test-int-signer-arm64 runs the hsmtest container as linux/arm64 under emulation and sets
// DRIZZLE_EXPECT_ARCH=arm64. The amd64 run of the same container leaves it unset.
func TestSignerImage_ArchIsArm64(t *testing.T) {
	if os.Getenv("DRIZZLE_EXPECT_ARCH") != "arm64" {
		t.Skip("DRIZZLE_EXPECT_ARCH is not arm64: this is not the arm64 run")
	}
	machine, err := exec.Command("uname", "-m").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(machine)); got != "aarch64" {
		t.Fatalf("uname -m = %q, want aarch64", got)
	}

	// The same cgo build the signer image runs, compiled natively in this container.
	bin := filepath.Join(t.TempDir(), "signer")
	build := exec.Command("go", "build", "-tags", "softhsm", "-o", bin, "github.com/Dentsun/drizzle-and-pour/services/signer/cmd/signer") //nolint:gosec // bin is under this test's own temporary directory
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	f, err := elf.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if f.Machine != elf.EM_AARCH64 {
		t.Fatalf("signer ELF machine = %v, want EM_AARCH64", f.Machine)
	}
}
