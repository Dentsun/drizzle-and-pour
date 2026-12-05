// Package idempotencytest is the shared test for the duplicate-request and concurrent-request rule
// (INV-5, AGENTS.md rule 5). A test wraps one call of the endpoint under test as a func that returns a
// string identifying the result (an ID, or a serialised response), then counts the effect itself.
package idempotencytest

import (
	"fmt"
	"sync"
	"testing"
)

// Duplicate calls twice in a row and fails the test unless both calls succeed with the same result.
func Duplicate(t testing.TB, call func() (string, error)) {
	t.Helper()
	results, errs := make([]string, 2), make([]error, 2)
	for i := range results {
		results[i], errs[i] = call()
	}
	if err := agree(results, errs); err != nil {
		t.Fatalf("duplicate request: %v", err)
	}
}

// Concurrent releases n calls together and fails the test unless every call succeeds with the same result.
func Concurrent(t testing.TB, n int, call func() (string, error)) {
	t.Helper()
	results, errs := make([]string, n), make([]error, n)
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			results[i], errs[i] = call()
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	if err := agree(results, errs); err != nil {
		t.Fatalf("%d concurrent requests: %v", n, err)
	}
}

func agree(results []string, errs []error) error {
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("call %d failed: %w", i, err)
		}
		if results[i] != results[0] {
			return fmt.Errorf("call %d returned %q, call 0 returned %q", i, results[i], results[0])
		}
	}
	return nil
}
