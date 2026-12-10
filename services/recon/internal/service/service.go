// Package service implements recon.v1.ReconService: a run reads the date from pour, the ledger, treasury, the
// network's advice and the bank's statement, checks it (package match) and stores the run and the exceptions it opens.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/queue"
)

// Deps are the services a run reads. It never writes to them.
type Deps struct {
	Ledger   ledgerv1.LedgerServiceClient
	Pour     pourv1.PourServiceClient
	Treasury treasuryv1.TreasuryServiceClient
	// HTTP reads the network's settlement advice from NetworkSimURL and the bank's statement from BankSimURL. An empty
	// BankSimURL runs without the bank leg.
	HTTP          *http.Client
	NetworkSimURL string
	BankSimURL    string
}

// Service is the ReconService server.
type Service struct {
	reconv1.UnimplementedReconServiceServer
	pool  *pgxpool.Pool
	deps  Deps
	clock clock.Clock
}

// New returns the server over a pool that connects as recon_app.
func New(pool *pgxpool.Pool, deps Deps, clk clock.Clock) *Service {
	return &Service{pool: pool, deps: deps, clock: clk}
}

// Run reconciles the date in one transaction behind a lock that serializes every run: a key already stored returns
// its run without reading anything, so a repeat, even a concurrent one, opens nothing twice. A failed read rolls the
// run back, leaving nothing stored.
func (s *Service) Run(ctx context.Context, req *reconv1.RunRequest) (*reconv1.RunResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	key := req.GetIdempotencyKey()
	if key == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	var out *reconv1.ReconRun
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.LockRuns(ctx); err != nil {
			return err
		}
		if run, err := q.GetRunByKey(ctx, key); err == nil {
			if !run.BusinessDate.Equal(date) {
				return status.Error(codes.FailedPrecondition, "this idempotency key already ran another business date")
			}
			out, err = stored(ctx, q, run)
			return err
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		day, err := s.read(ctx, req.GetBusinessDate())
		if err != nil {
			return err
		}
		out, err = s.record(ctx, tx, date, key, day)
		return err
	})
	if err != nil {
		return nil, toStatus("run", err)
	}
	return &reconv1.RunResponse{Run: out}, nil
}

// record stores a new run: its exceptions, including the items still pending since the previous run, its pending
// items and recon.completed.
func (s *Service) record(ctx context.Context, tx pgx.Tx, date time.Time, key string, day match.Day) (*reconv1.ReconRun, error) {
	q := db.New(tx)
	if day.Chain.GetBlockNumber() > math.MaxInt64 {
		return nil, fmt.Errorf("block number %d out of range", day.Chain.GetBlockNumber())
	}
	block := int64(day.Chain.GetBlockNumber()) //nolint:gosec // G115: checked just above
	prevID, err := q.LastRunID(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := q.ListPending(ctx, prevID)
	if err != nil {
		return nil, err
	}
	pending := slices.Concat(day.Chain.GetPending(), match.BankPending(day))
	findings := append(match.Check(day), stale(prev, pending)...)
	now := s.clock.Now()
	var opened int32
	for _, f := range findings {
		ok, err := queue.Open(ctx, tx, now, date, f)
		if err != nil {
			return nil, err
		}
		if ok {
			opened++
		}
	}
	runNo, err := q.NextRunNo(ctx, date)
	if err != nil {
		return nil, err
	}
	id, err := q.InsertRun(ctx, db.InsertRunParams{BusinessDate: date, RunNo: runNo, IdempotencyKey: key, BlockNumber: block, ExceptionsOpened: opened, Now: now})
	if err != nil {
		return nil, err
	}
	for _, p := range pending {
		if err := q.InsertPending(ctx, db.InsertPendingParams{RunID: id, Kind: p.GetKind(), Ref: p.GetRef(), AmountBase: p.GetAmountBase()}); err != nil {
			return nil, err
		}
	}
	ev, err := outbox.Enveloped("recon", day.Date, "recon.completed", now, otel.Traceparent(ctx), &eventsv1.ReconCompleted{
		BusinessDate: day.Date, RunNo: runNo, BlockNumber: day.Chain.GetBlockNumber(), ExceptionsOpened: opened,
		PendingCount: int32(len(pending)), //nolint:gosec // G115: a pending list never nears 2^31 items
	})
	if err != nil {
		return nil, err
	}
	if err := outbox.Insert(ctx, tx, ev); err != nil {
		return nil, err
	}
	run, err := q.GetRunByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return stored(ctx, q, run)
}

// stale finds the items pending now that the previous run listed as pending too.
func stale(prev []db.ListPendingRow, now []*treasuryv1.Pending) []match.Finding {
	seen := make(map[[2]string]bool, len(prev))
	for _, p := range prev {
		seen[[2]string{p.Kind, p.Ref}] = true
	}
	var out []match.Finding
	for _, p := range now {
		if seen[[2]string{p.GetKind(), p.GetRef()}] {
			out = append(out, match.Finding{Type: match.PendingStale, Ref: p.GetRef(), Detail: p.GetKind() + " still pending since the previous run"})
		}
	}
	return out
}

// stored builds the run from its rows, so a first call and its repeats return the same bytes.
func stored(ctx context.Context, q *db.Queries, run db.ReconRun) (*reconv1.ReconRun, error) {
	rows, err := q.ListPending(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	out := &reconv1.ReconRun{
		BusinessDate: run.BusinessDate.Format(queue.DateLayout), RunNo: run.RunNo, ExceptionsOpened: run.ExceptionsOpened,
		BlockNumber: uint64(run.BlockNumber), //nolint:gosec // G115: stored from a uint64 checked to fit
	}
	for _, p := range rows {
		out.Pending = append(out.Pending, &treasuryv1.Pending{Kind: p.Kind, Ref: p.Ref, AmountBase: p.AmountBase})
	}
	return out, nil
}

// read takes the chain at the newest block with 10 confirmations first, then the ledger's balances in one trial
// balance, then the ledger's bank_cash transactions and the bank's statement, then the rest of the day. The bank
// records an entry before the ledger posts it, so with bank_cash read before the statement every posted entry is on
// the statement, and anything recorded between the two is in flight on the bank's side, which the bank leg explains.
// The ledger is read without as_of: the ledger refuses an as_of ahead of its database clock, and recon's clock may be.
func (s *Service) read(ctx context.Context, date string) (match.Day, error) {
	chain, err := s.deps.Treasury.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
	if err != nil {
		return match.Day{}, unavailable("treasury", err)
	}
	tb, err := s.deps.Ledger.TrialBalance(ctx, &ledgerv1.TrialBalanceRequest{})
	if err != nil {
		return match.Day{}, unavailable("ledger", err)
	}
	ids := map[string]string{}
	for _, a := range tb.GetAccounts() {
		ids[a.GetAccountCode()] = a.GetAccountId()
	}
	var bank *match.Statement
	var bankCash []*ledgerv1.Transaction
	if s.deps.BankSimURL != "" {
		var err error
		if bankCash, err = s.transactions(ctx, ids["bank_cash"]); err != nil {
			return match.Day{}, unavailable("ledger", err)
		}
		// The closing balance is cumulative, like bank_cash, so it is read for today: the business date would miss
		// the bank's entries since.
		// shortcut: only today's entries can be in flight, so one still unposted from yesterday (or cut by bank-sim's
		// clock onto the next day) is a bank_mismatch; read the previous day's entries too if webhooks lag past midnight.
		bank = &match.Statement{}
		found, err := s.getJSON(ctx, s.deps.BankSimURL+"/v1/statements/"+s.clock.Now().UTC().Format(queue.DateLayout), bank)
		if err == nil && !found {
			err = errors.New("no statement")
		}
		if err != nil {
			return match.Day{}, unavailable("bank-sim", err)
		}
	}
	batch, err := s.deps.Pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
	if status.Code(err) == codes.NotFound {
		return match.Day{}, status.Error(codes.FailedPrecondition, "the business date was never closed")
	}
	if err != nil {
		return match.Day{}, unavailable("pour", err)
	}
	records, err := s.deps.Pour.ListClearingRecords(ctx, &pourv1.ListClearingRecordsRequest{BusinessDate: date})
	if err != nil {
		return match.Day{}, unavailable("pour", err)
	}
	np := map[string]*ledgerv1.Transaction{}
	txs, err := s.transactions(ctx, ids["network_payable"])
	if err != nil {
		return match.Day{}, unavailable("ledger", err)
	}
	for _, tx := range txs {
		np[tx.GetId()] = tx
	}
	advice := &match.Advice{}
	found, err := s.getJSON(ctx, s.deps.NetworkSimURL+"/v1/settlement-advice/"+url.PathEscape(date), advice)
	if err != nil {
		return match.Day{}, unavailable("network-sim", err)
	}
	if !found {
		advice = nil
	}
	// The batch names its current intent: after an operator's retry it is settlement:<date>:<n>, not the first one.
	var transfer *treasuryv1.Transfer
	if key := batch.GetBatch().GetTransferIntentKey(); key != "" {
		t, err := s.deps.Treasury.GetTransfer(ctx, &treasuryv1.GetTransferRequest{IntentKey: key})
		switch {
		case err == nil:
			transfer = t.GetTransfer()
		case status.Code(err) != codes.NotFound:
			return match.Day{}, unavailable("treasury", err)
		}
	}
	return match.Day{
		Date: date, Batch: batch.GetBatch(), Records: records.GetRecords(), NetworkPayable: np, Advice: advice,
		Transfer: transfer, Chain: chain, Ledger: match.LedgerBalances(tb.GetAccounts()), Bank: bank, BankCash: bankCash,
	}, nil
}

// transactions reads every transaction on the ledger account; none for an account the trial balance did not list.
// shortcut: it pages the account's whole history on each run; add a ledger read by transaction ID when that gets slow.
func (s *Service) transactions(ctx context.Context, accountID string) ([]*ledgerv1.Transaction, error) {
	var out []*ledgerv1.Transaction
	if accountID == "" {
		return out, nil
	}
	page := ""
	for {
		resp, err := s.deps.Ledger.ListTransactions(ctx, &ledgerv1.ListTransactionsRequest{Limit: 200, PageToken: page, AccountId: accountID})
		if err != nil {
			return nil, err
		}
		out = append(out, resp.GetTransactions()...)
		if page = resp.GetNextPageToken(); page == "" {
			return out, nil
		}
	}
}

// getJSON decodes a 200 reply into out; found is false on a 404.
func (s *Service) getJSON(ctx context.Context, u string, out any) (found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	resp, err := s.deps.HTTP.Do(req) //nolint:gosec // G704: a configured simulator URL
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return false, nil
	case http.StatusOK:
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return false, fmt.Errorf("decode %s: %w", u, err)
		}
		return true, nil
	}
	return false, fmt.Errorf("%s: status %d", u, resp.StatusCode)
}

// GetRun returns the date's latest run, rebuilt from its rows like a repeat of Run. It only reads.
func (s *Service) GetRun(ctx context.Context, req *reconv1.GetRunRequest) (*reconv1.GetRunResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	q := db.New(s.pool)
	run, err := q.GetLatestRun(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no run for this business date")
	}
	if err != nil {
		return nil, toStatus("get run", err)
	}
	out, err := stored(ctx, q, run)
	if err != nil {
		return nil, toStatus("get run", err)
	}
	return &reconv1.GetRunResponse{Run: out}, nil
}

// ListExceptions returns the exceptions in the order they opened, filtered by date, status and lifecycle when given.
func (s *Service) ListExceptions(ctx context.Context, req *reconv1.ListExceptionsRequest) (*reconv1.ListExceptionsResponse, error) {
	var params db.ListExceptionsParams
	if d := req.GetBusinessDate(); d != "" {
		date, err := parseDate(d)
		if err != nil {
			return nil, err
		}
		params.BusinessDate = &date
	}
	switch st := req.GetStatus(); st {
	case "":
	case "open", "resolved":
		params.Status = &st
	default:
		return nil, status.Error(codes.InvalidArgument, "status must be open, resolved or empty")
	}
	if lc := req.GetLifecycleId(); lc != "" {
		params.LifecycleID = &lc
	}
	rows, err := db.New(s.pool).ListExceptions(ctx, params)
	if err != nil {
		return nil, toStatus("list exceptions", err)
	}
	out := make([]*reconv1.Exception, len(rows))
	for i, r := range rows {
		out[i] = queue.Proto(r)
	}
	return &reconv1.ListExceptionsResponse{Exceptions: out}, nil
}

// ResolveException closes an open exception with the note. The update only changes an open row, so of two calls at
// once one resolves it and the other finds it resolved: under the same key it returns it, under another it refuses.
func (s *Service) ResolveException(ctx context.Context, req *reconv1.ResolveExceptionRequest) (*reconv1.ResolveExceptionResponse, error) {
	id, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "id must be a UUID")
	}
	key := req.GetIdempotencyKey()
	switch {
	case strings.TrimSpace(req.GetNote()) == "":
		return nil, status.Error(codes.InvalidArgument, "note is required")
	case key == "":
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	q, now := db.New(s.pool), s.clock.Now()
	ex, err := q.ResolveException(ctx, db.ResolveExceptionParams{ID: id, Note: &req.Note, ResolveKey: &key, Now: &now})
	if errors.Is(err, pgx.ErrNoRows) {
		ex, err = q.GetException(ctx, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, status.Error(codes.NotFound, "no such exception")
		case err == nil && (ex.ResolveKey == nil || *ex.ResolveKey != key):
			return nil, status.Error(codes.FailedPrecondition, "the exception is already resolved")
		}
	}
	if err != nil {
		return nil, toStatus("resolve exception", err)
	}
	return &reconv1.ResolveExceptionResponse{Exception: queue.Proto(ex)}, nil
}

func parseDate(s string) (time.Time, error) {
	d, err := time.Parse(queue.DateLayout, s)
	if err != nil {
		return time.Time{}, status.Error(codes.InvalidArgument, "business_date must be YYYY-MM-DD")
	}
	return d, nil
}

func unavailable(service string, err error) error {
	slog.Warn("recon: read failed", "service", service, "err", err)
	return status.Error(codes.Unavailable, service+" could not be read; retry")
}

// toStatus passes a gRPC status through and turns anything else into Internal.
func toStatus(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("recon call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
