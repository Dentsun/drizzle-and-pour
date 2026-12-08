package service

import (
	"context"
	"errors"
	"sync"
)

// errCardQueueFull refuses a tap whose card already has a full line; the tap is answered 91 at once.
var errCardQueueFull = errors.New("card queue full")

// cardQueue lets one tap per card at a time call policy and the ledger (ADR 0109). The rest wait here, holding no
// connection or transaction, instead of at the card's rows where the wait would count against each call's budget. It
// only orders work: the database's conditional updates still decide (INV-4), and across replicas they are all that
// stops a second approval.
type cardQueue struct {
	depth int
	mu    sync.Mutex
	lines map[string]*cardLine // by PAN HMAC, never the card number
}

type cardLine struct {
	turn chan struct{} // holds one token while the leader runs
	n    int           // taps in the line, the leader included; guarded by cardQueue.mu
}

func newCardQueue(depth int) *cardQueue {
	return &cardQueue{depth: depth, lines: map[string]*cardLine{}}
}

// enter waits for card's turn, at most until ctx ends. A line already depth long refuses at once. The caller must call
// leave when its calls are done.
func (q *cardQueue) enter(ctx context.Context, card string) (leave func(), err error) {
	q.mu.Lock()
	l := q.lines[card]
	if l == nil {
		l = &cardLine{turn: make(chan struct{}, 1)}
		q.lines[card] = l
	}
	if l.n >= q.depth {
		q.mu.Unlock()
		return nil, errCardQueueFull
	}
	l.n++
	q.mu.Unlock()

	leave = func() { <-l.turn; q.out(card, l) }
	// A free turn is taken even when ctx has ended, so the head of a line never loses a coin toss with ctx.Done.
	select {
	case l.turn <- struct{}{}:
		return leave, nil
	default:
	}
	select {
	case l.turn <- struct{}{}:
		return leave, nil
	case <-ctx.Done():
		q.out(card, l)
		return nil, ctx.Err()
	}
}

// out takes a tap off card's line and drops the line once it is empty, so the map holds only cards with taps.
func (q *cardQueue) out(card string, l *cardLine) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if l.n--; l.n == 0 {
		delete(q.lines, card)
	}
}
