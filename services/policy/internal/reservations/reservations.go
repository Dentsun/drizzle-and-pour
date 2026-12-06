// Package reservations ends daily-limit reservations. Two routes end the same reservation: the direct Release call
// the void loop makes, and the hold.released event the ledger publishes. Both go through the same conditional
// transition, so whichever arrives second finds nothing open and changes nothing (ADR 0029, ADR 0044).
package reservations

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// ErrUnknownReason is a hold.released whose reason policy cannot map to an outcome; no retry will change that.
var ErrUnknownReason = errors.New("hold.released has an unknown reason")

// ErrCounterDrift is a settle that finds the reservation or the day's counter not as the amounts say; a retry reads
// the same rows, so it is permanent and must not stall the partition (ADR 0044).
var ErrCounterDrift = errors.New("reservation and daily counter disagree")

const (
	statusReleased  = "released"
	statusCommitted = "committed"
)

// incrementKeyPrefix starts the key card-auth gives an increment at the ledger: "inc:<lifecycle_id>:<DE11>". The rest
// is the DE11 of the reservation the increment reserved under, so a voided increment names its own row.
const incrementKeyPrefix = "inc:"

// Release returns whatever is still open on the reservation of one authorization message to its spender's day.
// It reports how much that was; a reservation that is unknown or already ended gives 0 and no error.
func Release(ctx context.Context, q *db.Queries, lifecycleID, stan string) (int64, error) {
	r, err := q.LockOpenReservation(ctx, db.LockOpenReservationParams{LifecycleID: lifecycleID, Stan: stan})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return r.OpenMinor, settle(ctx, q, locked(r), r.OpenMinor, statusReleased)
}

// ApplyHoldReleased applies one hold.released event.
//
//   - An increment void names its key: that increment's reservation is released and no other.
//   - Any other release carries no key, so it is applied to the lifecycle's open reservations oldest first, for
//     released_minor in all. A release that leaves nothing held (remaining_held_minor 0) also releases whatever is
//     still open after that, such as an increment whose hold was never placed, even when the reason is CAPTURED.
//   - REVERSED and EXPIRED give the amount back to the day's counter. CAPTURED commits it: the clearing posts the
//     money, so the counter keeps it.
func ApplyHoldReleased(ctx context.Context, q *db.Queries, ev *eventsv1.HoldReleased) error {
	final := statusReleased
	switch ev.GetReason() {
	case eventsv1.HoldReleased_REASON_REVERSED, eventsv1.HoldReleased_REASON_EXPIRED:
	case eventsv1.HoldReleased_REASON_CAPTURED:
		final = statusCommitted
	default:
		return fmt.Errorf("%w: lifecycle %s, reason %s", ErrUnknownReason, ev.GetLifecycleId(), ev.GetReason())
	}
	if stan, ok := strings.CutPrefix(ev.GetIncrementKey(), incrementKeyPrefix+ev.GetLifecycleId()+":"); ok && final == statusReleased {
		_, err := Release(ctx, q, ev.GetLifecycleId(), stan)
		return err
	}
	rows, err := q.LockOpenReservationsOfLifecycle(ctx, ev.GetLifecycleId())
	if err != nil {
		return err
	}
	remaining := ev.GetReleasedMinor()
	for _, r := range rows {
		take := min(r.OpenMinor, remaining)
		if take > 0 {
			if err := settle(ctx, q, locked(r), take, final); err != nil {
				return err
			}
			remaining -= take
		}
		if left := r.OpenMinor - take; left > 0 && ev.GetRemainingHeldMinor() == 0 {
			if err := settle(ctx, q, locked(r), left, statusReleased); err != nil {
				return err
			}
		}
	}
	return nil
}

type locked db.LockOpenReservationRow

// settle takes amount out of a locked reservation's open part. A release also lowers the day's counter; a commit
// leaves it. The reservation ends (status final) when nothing is left open.
func settle(ctx context.Context, q *db.Queries, r locked, amount int64, final string) error {
	n, err := q.SettleReservation(ctx, db.SettleReservationParams{ID: r.ID, Amount: amount, Final: final})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: reservation %s: settle %d of %d open matched no row", ErrCounterDrift, r.ID, amount, r.OpenMinor)
	}
	if final != statusReleased {
		return nil
	}
	n, err = q.LowerUsage(ctx, db.LowerUsageParams{SpenderID: r.SpenderID, UsageDate: r.UsageDate, Amount: amount})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: reservation %s: limit_usage for %s is missing or below %d", ErrCounterDrift, r.ID, r.UsageDate.Format("2006-01-02"), amount)
	}
	return nil
}
