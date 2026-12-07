// Package closeday is the operator's day close: network-sim cuts the open business date's clearing file, then pour
// closes that date. The drizzlectl command and the end-to-end harness both use it, so a scenario closes a day the way
// an operator does.
package closeday

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
)

// Pour is the part of pour's gRPC client a day close uses.
type Pour interface {
	CloseDay(ctx context.Context, in *pourv1.CloseDayRequest, opts ...grpc.CallOption) (*pourv1.CloseDayResponse, error)
	GetBatch(ctx context.Context, in *pourv1.GetBatchRequest, opts ...grpc.CallOption) (*pourv1.GetBatchResponse, error)
}

// Cut is what network-sim reports for the date it just cut.
type Cut struct {
	BusinessDate string `json:"business_date"`
	RecordCount  int    `json:"record_count"`
	NetMinor     int64  `json:"net_minor"`
}

// CutDay asks network-sim to cut the open business date's file and open the next one. A date names the one expected to
// be open, so a retry after a lost reply cannot close the next day; empty closes whichever date is open. Each call uses
// a fresh Idempotency-Key. An error shows the refusal's code and status, never the body.
func CutDay(ctx context.Context, hc *http.Client, simURL, date string) (Cut, error) {
	body := map[string]string{}
	if date != "" {
		body["business_date"] = date
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Cut{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(simURL, "/")+"/v1/days/close", bytes.NewReader(raw))
	if err != nil {
		return Cut{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "close-day:"+uuid.NewString())
	resp, err := hc.Do(req)
	if err != nil {
		return Cut{}, fmt.Errorf("POST /v1/days/close: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Cut{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var refusal struct{ Error string }
		_ = json.Unmarshal(reply, &refusal)
		return Cut{}, fmt.Errorf("POST /v1/days/close: %s (HTTP %d)", refusal.Error, resp.StatusCode)
	}
	var cut Cut
	if err := json.Unmarshal(reply, &cut); err != nil || cut.BusinessDate == "" {
		return Cut{}, fmt.Errorf("POST /v1/days/close: the reply is not the expected JSON")
	}
	return cut, nil
}

// Settle starts pour's close of the date and waits until the batch stops moving on its own: settled (paid on chain, or a
// zero net), receivable (a negative net), or blocked (see its block_reason). Running, computed and settling are steps
// on the way. Blocked is an answer, not an error; the caller decides what it means. It waits until ctx ends.
func Settle(ctx context.Context, p Pour, date string, poll time.Duration) (*pourv1.Batch, error) {
	res, err := p.CloseDay(ctx, &pourv1.CloseDayRequest{BusinessDate: date})
	if err != nil {
		return nil, err
	}
	batch := res.GetBatch()
	for inProgress(batch.GetStatus()) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
		got, err := p.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
		if err != nil {
			return nil, err
		}
		batch = got.GetBatch()
	}
	return batch, nil
}

func inProgress(status string) bool {
	return status == "running" || status == "computed" || status == "settling"
}
