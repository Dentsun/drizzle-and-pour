package mtls_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/devca"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/mtls"
)

// The handshakes check validity against the wall clock, so the certificates are issued from it too.
var now = clock.System().Now()

// pki is a CA, a second CA nobody trusts, and the files each side reads.
type pki struct {
	dir       string
	ca, other *devca.CA
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	p := &pki{dir: t.TempDir()}
	var err error
	if p.ca, err = devca.NewCA(now, "drizzle dev CA"); err != nil {
		t.Fatal(err)
	}
	if p.other, err = devca.NewCA(now, "foreign CA"); err != nil {
		t.Fatal(err)
	}
	p.write(t, "ca.pem", p.ca.CertPEM)
	return p
}

func (p *pki) write(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// leaf issues a certificate from ca and returns its certificate and key paths.
func (p *pki) leaf(t *testing.T, ca *devca.CA, name string, usage x509.ExtKeyUsage, hosts ...string) (string, string) {
	t.Helper()
	l, err := ca.Issue(now, usage, hosts...)
	if err != nil {
		t.Fatal(err)
	}
	return p.write(t, name+".pem", l.CertPEM), p.write(t, name+"-key.pem", l.KeyPEM)
}

func (p *pki) signer(t *testing.T, ca *devca.CA) *tls.Config {
	t.Helper()
	cert, key := p.leaf(t, ca, "signer", x509.ExtKeyUsageServerAuth, "signer", "localhost", "127.0.0.1")
	cfg, err := mtls.ServerConfig(cert, key, filepath.Join(p.dir, "ca.pem"), "treasury")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func (p *pki) client(t *testing.T, ca *devca.CA, hosts ...string) *tls.Config {
	t.Helper()
	cert, key := p.leaf(t, ca, "client-"+hosts[0], x509.ExtKeyUsageClientAuth, hosts...)
	cfg, err := mtls.ClientConfig(cert, key, filepath.Join(p.dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// check serves the gRPC health service with server and calls it once with client. A TLS 1.3 client finishes its
// handshake before the server has checked the client's certificate, so only a real call shows a refusal.
func check(t *testing.T, server, client *tls.Config) error {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer(grpc.Creds(credentials.NewTLS(server)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(client)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	callCtx, callCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer callCancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(callCtx, &grpc_health_v1.HealthCheckRequest{})
	return err
}

func TestMTLS_TreasuryWithCert_Accepted(t *testing.T) {
	p := newPKI(t)
	if err := check(t, p.signer(t, p.ca), p.client(t, p.ca, "treasury")); err != nil {
		t.Fatalf("treasury's certificate was refused: %v", err)
	}
}

func TestMTLS_NoClientCert_Refused(t *testing.T) {
	p := newPKI(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(p.ca.CertPEM)
	if err := check(t, p.signer(t, p.ca), &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}); err == nil {
		t.Fatal("a client with no certificate was served")
	}
}

func TestMTLS_OtherCA_Refused(t *testing.T) {
	p := newPKI(t)
	if err := check(t, p.signer(t, p.ca), p.client(t, p.other, "treasury")); err == nil {
		t.Fatal("a treasury certificate from another CA was served")
	}
}

func TestMTLS_WrongSAN_Refused(t *testing.T) {
	p := newPKI(t)
	if err := check(t, p.signer(t, p.ca), p.client(t, p.ca, "pour")); err == nil {
		t.Fatal("a client certificate for pour was served")
	}
}

func TestMTLS_TreasuryRefusesForeignSigner(t *testing.T) {
	p := newPKI(t)
	if err := check(t, p.signer(t, p.other), p.client(t, p.ca, "treasury")); err == nil {
		t.Fatal("treasury talked to a signer whose certificate is from another CA")
	}
}

func TestMTLS_MissingFile_Error(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	if _, err := mtls.ServerConfig(missing, missing, missing, "treasury"); err == nil {
		t.Fatal("ServerConfig accepted missing files")
	}
	if _, err := mtls.ClientConfig(missing, missing, missing); err == nil {
		t.Fatal("ClientConfig accepted missing files")
	}
}
