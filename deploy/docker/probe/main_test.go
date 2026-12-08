package main

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/devca"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/mtls"
)

func TestProbe_TCP_ListeningIsHealthy(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	if err := probe(context.Background(), lis.Addr().String(), time.Second); err != nil {
		t.Fatalf("probe of a listening port: %v", err)
	}
}

func TestProbe_TCP_ClosedPortIsUnhealthy(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	if err := probe(context.Background(), addr, time.Second); err == nil {
		t.Fatal("probe of a closed port succeeded")
	}
}

func TestProbe_HTTP_OnlyTwoHundredIsHealthy(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	if err := probe(context.Background(), srv.URL, time.Second); err != nil {
		t.Fatalf("probe of a 200: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := probe(context.Background(), srv.URL, time.Second); err == nil {
		t.Fatal("probe of a 503 succeeded")
	}
}

// With certificate flags the probe makes a gRPC health check over mTLS, so it is healthy only when the server accepts
// the certificate it presents: a TLS 1.3 handshake alone would succeed before the server checks it.
func TestProbe_MTLS_HealthyOnlyWithAcceptedCert(t *testing.T) {
	now := clock.System().Now()
	ca, err := devca.NewCA(now, "probe test CA")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	issue := func(name string, usage x509.ExtKeyUsage, hosts ...string) (string, string) {
		l, err := ca.Issue(now, usage, hosts...)
		if err != nil {
			t.Fatal(err)
		}
		return write(name+".pem", l.CertPEM), write(name+"-key.pem", l.KeyPEM)
	}
	caFile := write("ca.pem", ca.CertPEM)
	srvCert, srvKey := issue("signer", x509.ExtKeyUsageServerAuth, "127.0.0.1")
	tlsCfg, err := mtls.ServerConfig(srvCert, srvKey, caFile, "treasury")
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	cert, key := issue("treasury", x509.ExtKeyUsageClientAuth, "treasury")
	if err := probeGRPC(context.Background(), lis.Addr().String(), cert, key, caFile, 5*time.Second); err != nil {
		t.Fatalf("probe with the treasury certificate: %v", err)
	}
	cert, key = issue("pour", x509.ExtKeyUsageClientAuth, "pour")
	if err := probeGRPC(context.Background(), lis.Addr().String(), cert, key, caFile, 5*time.Second); err == nil {
		t.Fatal("probe with a certificate the server refuses was healthy")
	}
}
