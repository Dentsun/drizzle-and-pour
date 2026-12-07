package main

import (
	"crypto/tls"
	"crypto/x509"
	"io/fs"
	"os"
	"path/filepath"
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
