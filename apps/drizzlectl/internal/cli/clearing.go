package cli

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
)

const (
	maxCloseDays = 31
	// settleWithin bounds the wait for one day: pour retries fetching a file network-sim has not cut without limit, so
	// the command is what gives up.
	settleWithin = 2 * time.Minute
)

// capture queues a purchase clearing record on network-sim's open business date, as a scripted merchant would. The
// control route does not cap it at the authorized amount, so it can clear a tip.
func (a *app) capture(ctx context.Context, args []string) error {
	var lifecycle, amount, key string
	final := true
	if _, err := flags("capture", args, []string{"lifecycle", "amount"}, func(fs *flag.FlagSet) {
		fs.StringVar(&lifecycle, "lifecycle", "", "")
		fs.StringVar(&amount, "amount", "", "")
		fs.BoolVar(&final, "final", true, "")
		fs.StringVar(&key, "key", "", "")
	}); err != nil {
		return err
	}
	cents, err := ParseAmount(amount)
	if err != nil {
		return usageError{"capture: " + err.Error()}
	}
	if cents == 0 {
		return usageError{"capture: the amount must be above zero"}
	}
	if key == "" {
		key = uuid.NewString()
	}
	var out struct {
		CaptureID    string `json:"capture_id"`
		BusinessDate string `json:"business_date"`
	}
	body := map[string]any{"lifecycle_id": lifecycle, "amount_minor": cents, "final": final}
	if err := a.call(ctx, "POST", a.simURL+"/v1/captures", "", key, body, &out); err != nil {
		return err
	}
	a.printf("capture_id %s\nbusiness_date %s\n", out.CaptureID, out.BusinessDate)
	return nil
}

// closeDay closes N business dates in a row: network-sim cuts the open date's file, pour closes that date, and the
// command waits until the batch is settled (paid on chain, or a zero net) or receivable. A blocked batch ends the run
// with its reason.
func (a *app) closeDay(ctx context.Context, args []string) error {
	days := 1
	if _, err := flags("close-day", args, nil, func(fs *flag.FlagSet) { fs.IntVar(&days, "days", 1, "") }); err != nil {
		return err
	}
	if days < 1 || days > maxCloseDays {
		return usageError{fmt.Sprintf("close-day: --days must be 1 to %d", maxCloseDays)}
	}
	pour, closePour, err := a.dialPour(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = closePour() }()
	expected := "" // the first cut closes whichever date is open; each later one names the day after the last cut
	for i := 1; i <= days; i++ {
		cut, err := closeday.CutDay(ctx, a.HTTP, a.simURL, expected)
		if err != nil {
			return err
		}
		if d, err := time.Parse(time.DateOnly, cut.BusinessDate); err == nil {
			expected = d.AddDate(0, 0, 1).Format(time.DateOnly)
		}
		batch, err := settle(ctx, pour, cut.BusinessDate, a.Poll)
		if err != nil {
			return fmt.Errorf("business date %s: %w", cut.BusinessDate, err)
		}
		line := fmt.Sprintf("business_date %s status %s records %d net %d", cut.BusinessDate, batch.GetStatus(), batch.GetRecordCount(), batch.GetNetMinor())
		if batch.GetStatus() != "blocked" {
			a.printf("%s\n", line)
			continue
		}
		a.printf("%s block_reason %s\n", line, batch.GetBlockReason())
		return fmt.Errorf("business date %s is blocked (%s): see drizzlectl exceptions --date %s; a shortfall clears after a treasury topup, anything else after drizzlectl resume-day --date %s",
			cut.BusinessDate, batch.GetBlockReason(), cut.BusinessDate, cut.BusinessDate)
	}
	return nil
}

// dialPour connects to pour and checks it answers. The connection is lazy, so without this probe an unreachable pour is
// found only after a cut, which leaves the date cut and never closed.
func (a *app) dialPour(ctx context.Context) (closeday.Pour, func() error, error) {
	pour, closePour, err := a.DialPour(a.pourTarget)
	if err != nil {
		return nil, nil, fmt.Errorf("pour %s: %w", a.pourTarget, err)
	}
	if _, err := pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: "2000-01-01"}); err != nil && status.Code(err) != codes.NotFound {
		_ = closePour()
		return nil, nil, fmt.Errorf("pour %s is not reachable, nothing was cut: %w", a.pourTarget, err)
	}
	return pour, closePour, nil
}

func settle(ctx context.Context, p closeday.Pour, date string, poll time.Duration) (*pourv1.Batch, error) {
	ctx, cancel := context.WithTimeout(ctx, settleWithin)
	defer cancel()
	return closeday.Settle(ctx, p, date, poll)
}
