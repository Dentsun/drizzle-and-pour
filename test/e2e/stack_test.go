//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The signer container serves only mTLS: a plaintext call is refused, never answered. Treasury reaching the signer at
// boot (it creates its key there) is the accepted side. The signer is a container in both harness modes.
func TestStack_SignerRejectsPlaintext(t *testing.T) {
	conn, err := grpc.NewClient(harness.SignerAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if resp, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{}); err == nil {
		t.Fatalf("the signer answered a plaintext health check: %s", resp.GetStatus())
	}
}
