package main

import (
	"crypto/tls"
	"crypto/x509"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func TestDevCA_GeneratesVerifiableChain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dev")
	if err := generate(dir, now); err != nil {
		t.Fatal(err)
	}
	caPEM, err := fs.ReadFile(os.DirFS(dir), "ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca.pem holds no certificate")
	}
	for _, c := range []struct {
		leaf  string
		usage x509.ExtKeyUsage
		names []string
	}{
		{"signer", x509.ExtKeyUsageServerAuth, []string{"signer", "localhost", "127.0.0.1"}},
		{"treasury", x509.ExtKeyUsageClientAuth, []string{"treasury"}},
	} {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, c.leaf+".pem"), filepath.Join(dir, c.leaf+"-key.pem"))
		if err != nil {
			t.Fatalf("%s: %v", c.leaf, err)
		}
		cert, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range c.names {
			if _, err := cert.Verify(x509.VerifyOptions{DNSName: name, Roots: roots, CurrentTime: now.Add(time.Hour), KeyUsages: []x509.ExtKeyUsage{c.usage}}); err != nil {
				t.Errorf("%s for %s: %v", c.leaf, name, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ca-key.pem")); !os.IsNotExist(err) {
		t.Errorf("the CA's private key was written (stat err %v); it must not outlive the run", err)
	}
}

// Windows does not keep POSIX modes, so there the test checks the modes devca asks for rather than the files' modes.
func TestDevCA_KeyFilesAreOwnerOnly(t *testing.T) {
	asked := map[string]fs.FileMode{}
	restore := chmod
	chmod = func(path string, mode fs.FileMode) error {
		asked[path] = mode
		return restore(path, mode)
	}
	t.Cleanup(func() { chmod = restore })

	dir := filepath.Join(t.TempDir(), "dev")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A leaf left by an interrupted run of the world-readable version: it must be tightened too.
	if err := os.WriteFile(filepath.Join(dir, "signer-key.pem"), []byte("stale"), 0o644); err != nil { //nolint:gosec // the stale file under test
		t.Fatal(err)
	}
	if err := generate(dir, now); err != nil {
		t.Fatal(err)
	}

	want := map[string]fs.FileMode{dir: 0o700}
	for _, f := range []string{"ca.pem", "signer.pem", "signer-key.pem", "treasury.pem", "treasury-key.pem"} {
		want[filepath.Join(dir, f)] = 0o600
	}
	for path, mode := range want {
		if asked[path] != mode {
			t.Errorf("%s: devca set mode %v, want %v", path, asked[path], mode)
		}
		if runtime.GOOS == "windows" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, want %v", path, info.Mode().Perm(), mode)
		}
	}
	if len(asked) != len(want) {
		t.Errorf("devca set modes on %v, want exactly %v", asked, want)
	}
}

func TestDevCA_RefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	if err := generate(dir, now); err != nil {
		t.Fatal(err)
	}
	before, err := fs.ReadFile(os.DirFS(dir), "ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	if err := generate(dir, now); err == nil {
		t.Fatal("a second run over an existing CA succeeded")
	}
	after, err := fs.ReadFile(os.DirFS(dir), "ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("the existing CA was replaced")
	}
}
