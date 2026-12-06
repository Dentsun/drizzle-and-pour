package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
)

// expirePageSize is how many candidate holds one query reads; ExpireHolds loops page after page until none are left.
const expirePageSize = 500

// ExpireHolds expires every active hold whose expires_at is at or before as_of, and returns the holds this call
// expired. as_of is required and comes from the caller's clock: the ledger never reads the wall clock for this.
// Each hold expires in its own database transaction (the hold row, then the balance row), keyed
// expire:<as_of UTC date>:<hold id>, so a long batch makes progress and keeps the lock order. A hold that was
// captured, released or expired by someone else in the meantime is skipped, never changed. A repeat call with the
// same as_of expires nothing more and returns no holds.
//
// A hold that fails does not stop the batch: it stays active, the rest are still expired, and after the last page the
// call returns an error naming the first failure and how many holds failed. The caller retries; holds already expired
// are committed and are not reported again, so the caller must not depend on the returned list for completeness.
//
// shortcut: the response lists every hold expired, so a huge backlog makes a huge response (gRPC's default 4 MB limit
// fails the call on the client somewhere past about 25,000 holds, after they are committed, and a repeat returns an
// empty list), upgrade: return a count once a close can expire more than some thousands of holds.
func (l *Ledger) ExpireHolds(ctx context.Context, req *ledgerv1.ExpireHoldsRequest) (*ledgerv1.ExpireHoldsResponse, error) {
	if as := req.GetAsOf(); as == nil || as.GetSeconds() == 0 && as.GetNanos() == 0 || as.CheckValid() != nil {
		return nil, invalid("as_of is required")
	}
	asOf := req.GetAsOf().AsTime()
	resp := &ledgerv1.ExpireHoldsResponse{}
	after := uuid.Nil
	var failures int
	var firstFailure error
	for {
		ids, err := db.New(l.pool).ListExpirableHoldIDs(ctx, db.ListExpirableHoldIDsParams{AsOf: asOf, After: after, PageSize: expirePageSize})
		if err != nil {
			return nil, failed("expire holds", err)
		}
		for _, id := range ids {
			var expired *db.Hold
			err := l.inTx(ctx, "expire hold", func(q *db.Queries, ev *events) error {
				var err error
				expired, err = expireHold(ctx, q, ev, id, asOf)
				return err
			})
			if ctx.Err() != nil {
				return nil, failed("expire holds", ctx.Err())
			}
			if err != nil {
				if failures++; firstFailure == nil {
					firstFailure = err
				}
				continue
			}
			if expired != nil {
				resp.Holds = append(resp.Holds, holdProto(*expired))
			}
		}
		if len(ids) < expirePageSize {
			if failures > 0 {
				return nil, status.Errorf(codes.Internal, "expire holds: %d holds failed and stay active, the others expired; first failure: %v", failures, firstFailure)
			}
			return resp, nil
		}
		after = ids[len(ids)-1]
	}
}

// expireHold expires one hold, or returns nil when it is no longer an active hold past asOf.
func expireHold(ctx context.Context, q *db.Queries, ev *events, id uuid.UUID, asOf time.Time) (*db.Hold, error) {
	hold, err := q.LockExpirableHold(ctx, db.LockExpirableHoldParams{ID: id, AsOf: asOf})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("expire:%s:%s", asOf.UTC().Format(time.DateOnly), hold.ID)
	if claimed, err := claim(ctx, q, hold.ID, key, eventExpire, hold.HeldMinor); err != nil || !claimed {
		return nil, err // a claimed key on a hold that is still active is not ours to act on: skip it
	}
	expired, err := q.ExpireActiveHold(ctx, hold.ID)
	if err != nil {
		return nil, err
	}
	return &expired, releaseFunds(ctx, q, ev, expired, hold.HeldMinor, eventsv1.HoldReleased_REASON_EXPIRED, "")
}
