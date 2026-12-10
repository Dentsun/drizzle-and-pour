package harness

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
)

// NetworkSettlement is network-sim's own check that a closed date was paid (GET /v1/settlements/{date}).
type NetworkSettlement struct {
	Settled  bool   `json:"settled"`
	NetMinor int64  `json:"net_minor"`
	TxHash   string `json:"tx_hash"`
}

// NetworkSettlement asks network-sim whether its settlement wallet received the date's net.
func (s *Stack) NetworkSettlement(t testing.TB, date string) NetworkSettlement {
	t.Helper()
	var out NetworkSettlement
	call(t, http.MethodGet, s.NetworkSimURL+"/v1/settlements/"+date, "", nil, http.StatusOK, &out)
	return out
}

// Batch reads pour's batch for a date.
func (s *Stack) Batch(t testing.TB, date string) *pourv1.Batch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
	if err != nil {
		t.Fatalf("pour GetBatch %s: %v", date, err)
	}
	return res.GetBatch()
}

// Reconcile runs recon for a date under a key of its own. Pour runs recon:<date> itself after the network's
// confirmation, and a repeat of a key returns the first run, so a test never takes that key: a run under it before pour's
// would become pour's run.
func (s *Stack) Reconcile(t testing.TB, date string) *reconv1.ReconRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := s.Recon.Run(ctx, &reconv1.RunRequest{BusinessDate: date, IdempotencyKey: "e2e-recon:" + date + ":" + uuid.NewString()})
	if err != nil {
		t.Fatalf("recon Run %s: %v", date, err)
	}
	return res.GetRun()
}

// Exceptions lists recon's exceptions for a date, open and resolved.
func (s *Stack) Exceptions(t testing.TB, date string) []*reconv1.Exception {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Recon.ListExceptions(ctx, &reconv1.ListExceptionsRequest{BusinessDate: date})
	if err != nil {
		t.Fatalf("recon ListExceptions %s: %v", date, err)
	}
	return res.GetExceptions()
}

// ClearingRecords reads pour's records of one payment, from every accepted file: the read behind the ops timeline's
// cleared stage.
func (s *Stack) ClearingRecords(t testing.TB, lifecycleID string) []*pourv1.ClearingRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Pour.ListClearingRecords(ctx, &pourv1.ListClearingRecordsRequest{LifecycleId: lifecycleID})
	if err != nil {
		t.Fatalf("pour ListClearingRecords for %s: %v", lifecycleID, err)
	}
	return res.GetRecords()
}

// LatestRun reads recon's latest run for a date, the read behind the ops timeline's reconciled stage.
func (s *Stack) LatestRun(t testing.TB, date string) *reconv1.ReconRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Recon.GetRun(ctx, &reconv1.GetRunRequest{BusinessDate: date})
	if err != nil {
		t.Fatalf("recon GetRun %s: %v", date, err)
	}
	return res.GetRun()
}

// OpenExceptionsFor lists the date's open exceptions that name a payment's lifecycle.
func (s *Stack) OpenExceptionsFor(t testing.TB, date, lifecycleID string) []*reconv1.Exception {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Recon.ListExceptions(ctx, &reconv1.ListExceptionsRequest{BusinessDate: date, Status: "open", LifecycleId: lifecycleID})
	if err != nil {
		t.Fatalf("recon ListExceptions %s for %s: %v", date, lifecycleID, err)
	}
	return res.GetExceptions()
}
