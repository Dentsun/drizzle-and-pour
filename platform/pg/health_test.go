package pg

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestHealthyTimesOutOnSilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	cfg := Config{Host: "127.0.0.1", Port: addr.Port, User: "u", Password: "p", Database: "d"}

	// The outer context outlives the 3s bound, so a missing internal timeout shows up as a slow call.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	start := time.Now()
	if err := Healthy(ctx, pool); err == nil {
		t.Fatal("Healthy returned nil for a server that never answers")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Healthy took %s, want under 3s", took)
	}
}

func TestHealthyNilPool(t *testing.T) {
	if err := Healthy(context.Background(), nil); err == nil {
		t.Fatal("want error for nil pool")
	}
}

func TestConfigFormattingRedactsPassword(t *testing.T) {
	c := Config{Host: "h", Port: 5432, User: "u", Password: "s3cr3t-pw", Database: "d"}
	for _, got := range []string{
		c.String(),
		fmtV("%v", c), fmtV("%+v", c), fmtV("%#v", c), fmtV("%s", &c),
	} {
		if strings.Contains(got, "s3cr3t-pw") {
			t.Errorf("password leaked: %s", got)
		}
	}
}

func fmtV(format string, v any) string { return fmt.Sprintf(format, v) }
