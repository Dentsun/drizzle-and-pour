// Command devca writes the local CA certificate and the signer and treasury leaves for the treasury-to-signer mTLS link
// (ADR 0083): devca [-out deploy/certs/dev]. It refuses to run over an existing CA, and never writes the CA's private
// key, so rotating means deleting the directory and running it again. `make certs` runs it.
package main

import (
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/devca"
)

func main() {
	out := flag.String("out", "deploy/certs/dev", "directory to write the certificates to")
	flag.Parse()
	if err := generate(*out, clock.System().Now()); err != nil {
		fmt.Fprintln(os.Stderr, "devca:", err)
		os.Exit(1)
	}
	fmt.Println("devca: wrote", *out)
}

// generate writes ca.pem, then signer.pem and treasury.pem with their -key.pem files. The signer's names cover the
// Compose dial (signer), the default target (localhost) and the host-mode dial and in-container probe (127.0.0.1).
func generate(dir string, now time.Time) error {
	caPath := filepath.Join(dir, "ca.pem")
	if _, err := os.Stat(caPath); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s exists (or cannot be checked: %v); delete the directory to rotate", caPath, err)
	}
	ca, err := devca.NewCA(now, "drizzle dev CA")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // readable for the containers, see write's shortcut
		return err
	}
	for _, l := range []struct {
		name  string
		usage x509.ExtKeyUsage
		hosts []string
	}{
		{"signer", x509.ExtKeyUsageServerAuth, []string{"signer", "localhost", "127.0.0.1"}},
		{"treasury", x509.ExtKeyUsageClientAuth, []string{"treasury"}},
	} {
		leaf, err := ca.Issue(now, l.usage, l.hosts...)
		if err != nil {
			return err
		}
		if err := write(filepath.Join(dir, l.name+".pem"), leaf.CertPEM); err != nil {
			return err
		}
		if err := write(filepath.Join(dir, l.name+"-key.pem"), leaf.KeyPEM); err != nil {
			return err
		}
	}
	// Last, so an interrupted run leaves no CA behind and the next run (and make's file target) starts over.
	return write(caPath, ca.CertPEM)
}

// shortcut: dev keys are world-readable so the containers' non-root users (signer 10001, distroless 65532) can read
// the read-only bind mount on a Linux host; hosted keys come from Kubernetes Secrets instead.
func write(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644) //nolint:gosec // see the shortcut above
}
