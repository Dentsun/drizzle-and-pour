package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
