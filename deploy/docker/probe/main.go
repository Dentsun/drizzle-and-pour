// Command probe is the health check of the service images. They hold no shell and no curl, so Compose runs this
// binary: `probe host:port` succeeds when the port accepts a connection, `probe http://host:port/path` when the
// URL answers 200, and `probe -cert c -key k -ca ca host:port` when a gRPC health check over mTLS answers SERVING
// (the signer, which serves only callers with an accepted certificate). It exits 0 when healthy and 1 otherwise.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/Dentsun/drizzle-and-pour/platform/mtls"
)

const timeout = 3 * time.Second

func main() {
	cert := flag.String("cert", "", "client certificate (PEM): with -key and -ca, make a gRPC health check over mTLS")
	key := flag.String("key", "", "client private key (PEM)")
	ca := flag.String("ca", "", "CA the server's certificate must chain to (PEM)")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: probe host:port | probe http://host:port/path | probe -cert c -key k -ca ca host:port")
		os.Exit(2)
	}
	var err error
	if *cert != "" || *key != "" || *ca != "" {
		err = probeGRPC(context.Background(), flag.Arg(0), *cert, *key, *ca, timeout)
	} else {
		err = probe(context.Background(), flag.Arg(0), timeout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

// probeGRPC is healthy when the server at target answers a health check for the whole server with SERVING.
func probeGRPC(ctx context.Context, target, certFile, keyFile, caFile string, within time.Duration) error {
	cfg, err := mtls.ClientConfig(certFile, keyFile, caFile)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	resp, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		return err
	}
	if resp.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("%s is %s", target, resp.GetStatus())
	}
	return nil
}

func probe(ctx context.Context, target string, within time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	if !strings.HasPrefix(target, "http://") {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil) //nolint:gosec // the target is the health check argument in the image's own Compose file
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // same target as above
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", target, resp.StatusCode)
	}
	return nil
}
