// Package grpcx wraps grpc.Server with the standard health service, OpenTelemetry tracing and context-driven shutdown.
package grpcx

import (
	"context"
	"errors"
	"net"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// Server is a gRPC server with grpc.health.v1.Health registered. The embedded
// *grpc.Server is for registering services; use Serve below, not the embedded one.
type Server struct {
	*grpc.Server
	// StopTimeout bounds how long Serve waits for open streams (a health Watch ends only when
	// its client cancels) after ctx is cancelled before it forces a stop. NewServer sets 10s.
	StopTimeout time.Duration
	health      *health.Server
}

// NewServer returns a server whose overall health ("") starts as SERVING. It traces every RPC except
// health checks through the global OpenTelemetry providers, which record nothing until otel.Setup runs.
func NewServer(opts ...grpc.ServerOption) *Server {
	tracing := grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(filters.Not(filters.HealthCheck()))))
	srvOpts := append([]grpc.ServerOption{tracing}, opts...)
	s := &Server{Server: grpc.NewServer(srvOpts...), StopTimeout: 10 * time.Second, health: health.NewServer()}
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
// and stops gracefully, waiting up to StopTimeout for in-flight RPCs before forcing a stop.
// It returns nil after a clean or forced stop.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- s.Server.Serve(lis) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		s.health.Shutdown()
		graceful := make(chan struct{})
		go func() { s.GracefulStop(); close(graceful) }()
		select {
		case <-graceful:
		case <-time.After(s.StopTimeout):
			s.Stop()
		}
		// A stop that lands before the Serve goroutine starts makes it return ErrServerStopped.
		if err := <-errc; !errors.Is(err, grpc.ErrServerStopped) {
			return err
		}
		return nil
	}
}
