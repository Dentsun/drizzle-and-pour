package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMarkPoolConfig_FullIdleAndNeverPinged(t *testing.T) {
	c, err := pgxpool.ParseConfig("postgres://u:p@localhost/db")
	if err != nil {
		t.Fatal(err)
	}

	got := markPoolConfig(c)

	if got.MinConns != markPoolConns || got.MaxConns != markPoolConns || got.MinIdleConns != markPoolConns {
		t.Errorf("min %d, max %d, min idle %d, want all %d", got.MinConns, got.MaxConns, got.MinIdleConns, markPoolConns)
	}
	if got.ShouldPing == nil || got.ShouldPing(context.Background(), pgxpool.ShouldPingParams{}) {
		t.Error("the mark pool pings a connection on acquire")
	}
}
