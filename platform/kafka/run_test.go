package kafka

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// fakeSource serves scripted batches, then cancels the context so run returns. calls is the order of its events.
type fakeSource struct {
	batches   [][]Record
	cancel    context.CancelFunc
	calls     []string
	deadErr   error
	deadAfter []Record
}

func (f *fakeSource) Poll(ctx context.Context) ([]Record, error) {
	if len(f.batches) == 0 {
		f.cancel()
		return nil, ctx.Err()
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}

func (f *fakeSource) Commit(context.Context) error { f.calls = append(f.calls, "commit"); return nil }

func (f *fakeSource) DeadLetter(_ context.Context, r Record, _ error) error {
	f.calls = append(f.calls, "dlq")
	f.deadAfter = append(f.deadAfter, r)
	return f.deadErr
}

func newSource(batches ...[]Record) (*fakeSource, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	return &fakeSource{batches: batches, cancel: cancel}, ctx
}

func noPause(int) time.Duration { return 0 }

func rec(offset int64) Record { return Record{Topic: "drizzle.card.v1", Offset: offset} }

func TestRun_RetriesThenSucceedsWithoutDeadLetter(t *testing.T) {
	src, ctx := newSource([]Record{rec(1)})
	attempts := 0
	err := run(ctx, src, func(context.Context, Record) error {
		attempts++
		if attempts < 3 {
			return errors.New("transient")
		}
		return nil
	}, noPause)
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || !reflect.DeepEqual(src.calls, []string{"commit"}) {
		t.Fatalf("attempts = %d, calls = %v; want 3 attempts, a commit and no dead letter", attempts, src.calls)
	}
}

func TestRun_DeadLettersAfterFiveFailuresAndKeepsGoing(t *testing.T) {
	src, ctx := newSource([]Record{rec(1), rec(2)})
	var seen []int64
	err := run(ctx, src, func(_ context.Context, r Record) error {
		seen = append(seen, r.Offset)
		if r.Offset == 1 {
			return errors.New("poison")
		}
		return nil
	}, noPause)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, []int64{1, 1, 1, 1, 1, 2}) {
		t.Fatalf("handled offsets = %v, want five attempts at 1 and one at 2", seen)
	}
	if len(src.deadAfter) != 1 || src.deadAfter[0].Offset != 1 {
		t.Fatalf("dead-lettered = %+v, want only offset 1", src.deadAfter)
	}
	if !reflect.DeepEqual(src.calls, []string{"dlq", "commit"}) {
		t.Fatalf("calls = %v, want the dead letter written before the offsets are committed", src.calls)
	}
}

func TestRun_CommitsOnlyAfterTheWholeBatch(t *testing.T) {
	src, ctx := newSource([]Record{rec(1), rec(2), rec(3)})
	handled := 0
	err := run(ctx, src, func(_ context.Context, r Record) error {
		handled++
		return nil
	}, noPause)
	if err != nil {
		t.Fatal(err)
	}
	if handled != 3 || !reflect.DeepEqual(src.calls, []string{"commit"}) {
		t.Fatalf("handled %d, calls = %v; want three records and one commit", handled, src.calls)
	}
}

func TestRun_DeadLetterFailureStopsWithoutCommit(t *testing.T) {
	src, ctx := newSource([]Record{rec(1)})
	src.deadErr = errors.New("broker down")
	err := run(ctx, src, func(context.Context, Record) error { return errors.New("poison") }, noPause)
	if !errors.Is(err, src.deadErr) {
		t.Fatalf("err = %v, want the dead-letter failure", err)
	}
	if !reflect.DeepEqual(src.calls, []string{"dlq"}) {
		t.Fatalf("calls = %v, want one dead-letter attempt and no commit", src.calls)
	}
}

func TestRun_CancelMidBatchCommitsNothing(t *testing.T) {
	src, ctx := newSource([]Record{rec(1), rec(2)})
	err := run(ctx, src, func(_ context.Context, r Record) error {
		if r.Offset == 2 {
			src.cancel()
			return errors.New("interrupted")
		}
		return nil
	}, noPause)
	if err != nil {
		t.Fatal(err)
	}
	// Commit would also commit record 2, which was never handled: it must be delivered again after a restart.
	if len(src.calls) != 0 {
		t.Fatalf("calls = %v, want none", src.calls)
	}
}
