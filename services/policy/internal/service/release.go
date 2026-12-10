package service

import (
	"context"
	"time"

	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/reservations"
)

// Release ends the reservation of one (lifecycle_id, stan) and gives its open amount back to the day it was counted in.
// It is the same conditional transition the hold.released event applies, so a repeat or the event arriving first leave
// nothing to do. It takes the same (lifecycle_id, stan) claim as Authorize, so a Release that arrives while that
// Authorize is still open waits for its commit and then releases it. A Release that finds no reservation at all leaves
// a tombstone under the claim, and the Authorize it overtook is declined (ADR 0116). A counter that disagrees with the
// reservation is an Internal error (reservations.ErrCounterDrift), never swallowed.
func (p *Policy) Release(ctx context.Context, req *policyv1.ReleaseRequest) (*policyv1.ReleaseResponse, error) {
	if err := validateKey(req.GetLifecycleId(), req.GetStan()); err != nil {
		return nil, err
	}
	var released int64
	err := p.inTx(ctx, "release", func(q *db.Queries) error {
		if err := q.LockDecisionKey(ctx, db.LockDecisionKeyParams{LifecycleID: req.GetLifecycleId(), Stan: req.GetStan()}); err != nil {
			return err
		}
		var err error
		if released, err = reservations.Release(ctx, q, req.GetLifecycleId(), req.GetStan()); err != nil || released > 0 {
			return err
		}
		return q.InsertTombstone(ctx, db.InsertTombstoneParams{
			LifecycleID: req.GetLifecycleId(), Stan: req.GetStan(), UsageDate: p.clock.Now().UTC().Truncate(24 * time.Hour),
		})
	})
	if err != nil {
		return nil, err
	}
	return &policyv1.ReleaseResponse{ReleasedMinor: released}, nil
}
