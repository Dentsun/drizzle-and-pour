// Package grpcx wraps grpc.Server with the standard health service and context-driven shutdown.
package grpcx

import (
	"context"
	"errors"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// Server is a gRPC server with grpc.health.v1.Health registered. The embedded
// *grpc.Server is for registering services; use Serve below, not the embedded one.
type Server struct {
	*grpc.Server
	health *health.Server
}

// NewServer returns a server whose overall health ("") starts as SERVING.
func NewServer(opts ...grpc.ServerOption) *Server {
	s := &Server{Server: grpc.NewServer(opts...), health: health.NewServer()}
	grpc_health_v1.RegisterHealthServer(s.Server, s.health)
	return s
}

// SetServing sets the health status of service; the empty name is the whole server.
func (s *Server) SetServing(service string, ok bool) {
	status := grpc_health_v1.HealthCheckResponse_NOT_SERVING
	if ok {
		status = grpc_health_v1.HealthCheckResponse_SERVING
	}
	s.health.SetServingStatus(service, status)
}

// Serve accepts connections on lis until ctx is cancelled, then reports NOT_SERVING
// and stops gracefully, waiting for in-flight RPCs. It returns nil after a clean stop.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- s.Server.Serve(lis) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		s.health.Shutdown()
		s.GracefulStop()
		// A stop that lands before the Serve goroutine starts makes it return ErrServerStopped.
		if err := <-errc; !errors.Is(err, grpc.ErrServerStopped) {
			return err
		}
		return nil
	}
}
