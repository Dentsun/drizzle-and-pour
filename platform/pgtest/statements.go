package pgtest

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5"
)

// Statements is a pgx tracer that keeps the SQL text of every statement its pool runs, in order. A test reads it to
// check what a transaction does while it holds a row lock.
type Statements struct {
	mu  sync.Mutex
	sql []string
}

func (s *Statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sql = append(s.sql, data.SQL)
	return ctx
}

func (*Statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Take returns the statements recorded since the last Take.
func (s *Statements) Take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sql
	s.sql = nil
	return out
}

// BeforeCommit is the statement the last transaction in sql ran just before its commit, or "" when there is none.
func BeforeCommit(sql []string) string {
	for i := len(sql) - 1; i > 0; i-- {
		if sql[i] == "commit" {
			return sql[i-1]
		}
	}
	return ""
}
