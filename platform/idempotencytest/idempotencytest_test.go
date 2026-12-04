package idempotencytest

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAgree(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		results []string
		errs    []error
		want    string // substring of the error, empty for success
	}{
		{"same result", []string{"a", "a", "a"}, []error{nil, nil, nil}, ""},
		{"one call failed", []string{"a", "", "a"}, []error{nil, boom, nil}, "call 1 failed: boom"},
		{"different results", []string{"a", "a", "b"}, []error{nil, nil, nil}, `call 2 returned "b", call 0 returned "a"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := agree(tt.results, tt.errs)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("got %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestHelpersAcceptAnIdempotentCall(t *testing.T) {
	call := func() (string, error) { return "same", nil }
	Duplicate(t, call)
	Concurrent(t, 20, call)
}

func TestConcurrentRunsEveryCall(t *testing.T) {
	var calls atomic.Int32
	Concurrent(t, 20, func() (string, error) { calls.Add(1); return "x", nil })
	if calls.Load() != 20 {
		t.Fatalf("%d calls, want 20", calls.Load())
	}
}
