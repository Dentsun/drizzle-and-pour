package service_test

import (
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth/opsauthtest"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/service"
)

// The new reads sit behind the ops authentication: without the credentials a handler is never reached, with them it
// answers (a request it refuses before the database, so none is needed here).
func TestOpsReads_RefuseWithoutCredentials(t *testing.T) {
	anonymous, operator := opsauthtest.Serve(t, func(s *grpc.Server) {
		reconv1.RegisterReconServiceServer(s, service.New(nil, service.Deps{}, clock.System()))
	})
	for name, call := range map[string]func(reconv1.ReconServiceClient) error{
		"GetRun": func(c reconv1.ReconServiceClient) error {
			_, err := c.GetRun(t.Context(), &reconv1.GetRunRequest{BusinessDate: "2026-12-5"})
			return err
		},
		"ListExceptions": func(c reconv1.ReconServiceClient) error {
			_, err := c.ListExceptions(t.Context(), &reconv1.ListExceptionsRequest{LifecycleId: "lc-a", Status: "closed"})
			return err
		},
	} {
		if err := call(reconv1.NewReconServiceClient(anonymous)); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s without credentials: %v, want Unauthenticated", name, err)
		}
		if err := call(reconv1.NewReconServiceClient(operator)); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s with credentials: %v, want InvalidArgument from the handler", name, err)
		}
	}
}
