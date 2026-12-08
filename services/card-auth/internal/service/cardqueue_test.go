package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestCardQueue_OneLeaderPerCard(t *testing.T) {
	q := newCardQueue(32)
	var mu sync.Mutex
	active, most := map[string]int{}, map[string]int{}
	var wg sync.WaitGroup
	for i := range 20 {
		card := []string{"card-a", "card-b"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			leave, err := q.enter(context.Background(), card)
			if err != nil {
				t.Error(err)
				return
			}
			defer leave()
			mu.Lock()
			active[card]++
			most[card] = max(most[card], active[card])
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			active[card]--
			mu.Unlock()
		}()
	}
	wg.Wait()
	if most["card-a"] != 1 || most["card-b"] != 1 {
		t.Errorf("most taps inside at once per card: %v, want 1 each", most)
	}

	// Another card's tap is not held up by a leader.
	leaveA, err := q.enter(context.Background(), "card-a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	leaveB, err := q.enter(ctx, "card-b")
	if err != nil {
		t.Fatalf("card-b waited behind card-a's leader: %v", err)
	}
	leaveB()

	// A follower's wait ends with its context.
	short, cancelShort := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelShort()
	if _, err := q.enter(short, "card-a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("follower past its deadline: err %v, want DeadlineExceeded", err)
	}
	leaveA()

	if n := q.cards(); n != 0 {
		t.Errorf("%d cards still in the queue after every tap left, want 0", n)
	}
}

func TestCardQueue_FullQueueRepliesNinetyOneAtOnce(t *testing.T) {
	q := newCardQueue(2)
	leave, err := q.enter(context.Background(), "card-a")
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan error, 1)
	go func() {
		l, err := q.enter(context.Background(), "card-a")
		if err == nil {
			l()
		}
		waiting <- err
	}()
	eventuallyUnit(t, "the follower to join the line", func() bool { return q.inLine("card-a") == 2 })

	// A background context never ends, so a line that made the tap wait instead of refusing would hang here.
	if _, err = q.enter(context.Background(), "card-a"); !errors.Is(err, errCardQueueFull) {
		t.Fatalf("third tap: err %v, want errCardQueueFull", err)
	}
	if leaveB, err := q.enter(context.Background(), "card-b"); err != nil {
		t.Errorf("another card refused while card-a is full: %v", err)
	} else {
		leaveB()
	}

	leave()
	if err := <-waiting; err != nil {
		t.Fatalf("follower: %v", err)
	}
}

// cards is how many cards have a line.
func (q *cardQueue) cards() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.lines)
}

// inLine is how many taps of card are in its line, the leader included.
func (q *cardQueue) inLine(card string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if l := q.lines[card]; l != nil {
		return l.n
	}
	return 0
}

func eventuallyUnit(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCardQueue_FreeTurnIsTakenEvenWhenCtxHasEnded(t *testing.T) {
	q := newCardQueue(32)
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	leave, err := q.enter(ended, "card-a")
	if err != nil {
		t.Fatalf("head of an empty line with an ended ctx: %v, want the turn", err)
	}
	if _, err := q.enter(ended, "card-a"); !errors.Is(err, context.Canceled) {
		t.Errorf("second tap with an ended ctx while the turn is held: %v, want context.Canceled", err)
	}
	leave()
	if len(q.lines) != 0 {
		t.Errorf("%d lines left, want none", len(q.lines))
	}
}
