// Package service implements treasury.v1.TreasuryService: it stores settlement intents and starts their Transfer
// workflow, reads transfers from treasury's database, checks liquidity on chain, gives each customer one deposit
// address, and reads the on-chain balances recon compares with the ledger.
package service

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// Starter starts a workflow; client.Client satisfies it.
type Starter interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
}

// Options are the service's settings.
type Options struct {
	// TaskQueue is where Transfer runs start.
	TaskQueue string
	// Treasury is the treasury key's address; Token is the USDC contract.
	Treasury, Token common.Address
	// Confirmations make a block final; EnsureLiquidity reads the newest final block.
	Confirmations int
	// BufferMinor is the cents EnsureLiquidity wants on top of the net.
	BufferMinor int64
	Clock       clock.Clock
	// Signer creates the deposit keys.
	Signer signerv1.SignerServiceClient
	// Ramp is true when a ramp provider is configured: a short EnsureLiquidity then buys the shortfall.
	Ramp bool
	// RampMock is the local mock ramp provider, nil for any other provider or none: SetRampProviderFaults needs it.
	RampMock *ramp.Mock
}

// Service is the TreasuryService server.
type Service struct {
	treasuryv1.UnimplementedTreasuryServiceServer
	pool  *pgxpool.Pool
	chain chain.Adapter
	wf    Starter
	o     Options
}

// New returns the server.
func New(pool *pgxpool.Pool, c chain.Adapter, wf Starter, o Options) *Service {
	return &Service{pool: pool, chain: c, wf: wf, o: o}
}

// SendSettlement stores the settlement intent with its nonce, starts its Transfer workflow and returns the stored row
// without waiting for the chain. The intent key is the workflow ID under REJECT_DUPLICATE, so a repeat, even a
// concurrent one or one after a start that failed, makes no second intent, nonce or run (INV-7). A retry key is
// refused while another intent of its date can still confirm.
func (s *Service) SendSettlement(ctx context.Context, req *treasuryv1.SendSettlementRequest) (*treasuryv1.SendSettlementResponse, error) {
	key := req.GetIntentKey()
	if _, ok := transfer.SettlementDate(key); !ok {
		return nil, status.Error(codes.InvalidArgument, `intent_key must be "settlement:<YYYY-MM-DD>" or "settlement:<YYYY-MM-DD>:<n>"`)
	}
	if !common.IsHexAddress(req.GetToAddress()) {
		return nil, status.Error(codes.InvalidArgument, "to_address must be a 0x-prefixed hex address")
	}
	if req.GetAmountMinor() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "amount_minor must be positive")
	}
	if req.GetAmountMinor() > math.MaxInt64/usdc.BaseUnitsPerCent {
		return nil, status.Error(codes.InvalidArgument, "amount_minor is out of range")
	}
	in, err := transfer.Settlement(key, s.o.Treasury, s.o.Token, common.HexToAddress(req.GetToAddress()),
		usdc.BaseFromCents(req.GetAmountMinor()), s.o.Clock.Now())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "amount_minor is out of range")
	}
	row, err := transfer.Plan(ctx, s.pool, s.chain, in)
	switch {
	case errors.Is(err, transfer.ErrIntentMismatch):
		return nil, status.Error(codes.FailedPrecondition, "this intent key was used with another amount or recipient")
	case errors.Is(err, transfer.ErrSettlementOpen):
		return nil, status.Error(codes.FailedPrecondition, "another settlement intent of this business date can still confirm")
	case errors.Is(err, transfer.ErrChain):
		slog.Warn("treasury: plan settlement", "intent_key", key, "err", err)
		return nil, status.Error(codes.Unavailable, "the chain cannot be reached; retry")
	case err != nil:
		return nil, internal("send settlement", err)
	}
	// Started even for a stored row: an earlier call may have stored it and then failed to start.
	_, err = s.wf.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: key, TaskQueue: s.o.TaskQueue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, transfer.Transfer, key)
	var done *serviceerror.WorkflowExecutionAlreadyStarted // a completed run under REJECT_DUPLICATE
	if err != nil && !errors.As(err, &done) {
		slog.Warn("treasury: start transfer", "intent_key", key, "err", err)
		return nil, status.Error(codes.Unavailable, "the transfer is stored but could not be started; retry")
	}
	return &treasuryv1.SendSettlementResponse{Transfer: transferOf(row)}, nil
}

// CancelUnverified runs the operator's recovery of an unverified settlement transfer (transfer.CancelUnverified) and,
// whenever the transfer is cancelling, starts its Resolve workflow under "cancel:<intent_key>" with REJECT_DUPLICATE,
// so a repeat sends no second cancel. A refusal is FailedPrecondition whose message starts with its reason.
func (s *Service) CancelUnverified(ctx context.Context, req *treasuryv1.CancelUnverifiedRequest) (*treasuryv1.CancelUnverifiedResponse, error) {
	key := req.GetIntentKey()
	if _, ok := transfer.SettlementDate(key); !ok {
		return nil, status.Error(codes.InvalidArgument, `intent_key must be "settlement:<YYYY-MM-DD>" or "settlement:<YYYY-MM-DD>:<n>"`)
	}
	row, err := transfer.CancelUnverified(ctx, s.pool, s.chain, s.o.Clock, s.o.Confirmations, key)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, status.Error(codes.NotFound, "no transfer has this intent key")
	case errors.Is(err, transfer.ErrNotUnverified), errors.Is(err, transfer.ErrStillPending), errors.Is(err, transfer.ErrNonceUsed),
		errors.Is(err, transfer.ErrBadReceipt), errors.Is(err, transfer.ErrCancelUnverified):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, transfer.ErrChain):
		slog.Warn("treasury: cancel unverified", "intent_key", key, "err", err)
		return nil, status.Error(codes.Unavailable, "the chain cannot be reached; retry")
	case err != nil:
		return nil, internal("cancel unverified", err)
	}
	cancelKey := "cancel:" + key
	if row.Status == transfer.Cancelling {
		_, err = s.wf.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: cancelKey, TaskQueue: s.o.TaskQueue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		}, transfer.Resolve, key)
		var done *serviceerror.WorkflowExecutionAlreadyStarted
		if err != nil && !errors.As(err, &done) {
			slog.Warn("treasury: start resolve", "intent_key", key, "err", err)
			return nil, status.Error(codes.Unavailable, "the cancel is stored but could not be started; retry")
		}
	}
	resp := &treasuryv1.CancelUnverifiedResponse{Transfer: transferOf(row)}
	if _, err := db.New(s.pool).GetTransfer(ctx, cancelKey); err == nil {
		resp.CancelIntentKey = cancelKey
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal("cancel unverified", err)
	}
	return resp, nil
}

// GetTransfer returns the stored transfer; NotFound for an unknown key.
func (s *Service) GetTransfer(ctx context.Context, req *treasuryv1.GetTransferRequest) (*treasuryv1.GetTransferResponse, error) {
	row, err := db.New(s.pool).GetTransfer(ctx, req.GetIntentKey())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no transfer has this intent key")
	}
	if err != nil {
		return nil, internal("get transfer", err)
	}
	return &treasuryv1.GetTransferResponse{Transfer: transferOf(row)}, nil
}

// EnsureLiquidity compares treasury's whole cents of USDC at the newest final block with the net plus the buffer. With
// the ramp off it moves no money. With it on, a short call stores the date's one Ramp order for the shortfall (a later
// call keeps the stored amount), re-arms a failed order when rearm is above the order's count, and starts the order's
// Ramp workflow while it is in progress; a ready call only reports an existing order.
func (s *Service) EnsureLiquidity(ctx context.Context, req *treasuryv1.EnsureLiquidityRequest) (*treasuryv1.EnsureLiquidityResponse, error) {
	day, ok := strings.CutPrefix(req.GetIntentKey(), "liq:")
	date, err := time.Parse("2006-01-02", day)
	if !ok || err != nil {
		return nil, status.Error(codes.InvalidArgument, `intent_key must be "liq:<YYYY-MM-DD>"`)
	}
	if req.GetNetMinor() < 0 || req.GetNetMinor() > math.MaxInt64-s.o.BufferMinor {
		return nil, status.Error(codes.InvalidArgument, "net_minor must not be negative or out of range")
	}
	head, err := s.chain.Head(ctx)
	if err != nil {
		slog.Warn("treasury: liquidity head", "err", err)
		return nil, status.Error(codes.Unavailable, "the chain cannot be reached; retry")
	}
	base, err := s.chain.TokenBalance(ctx, s.o.Treasury, transfer.ConfirmedHeight(head, s.o.Confirmations))
	if err != nil {
		slog.Warn("treasury: liquidity balance", "err", err)
		return nil, status.Error(codes.Unavailable, "the chain cannot be reached; retry")
	}
	cents, _ := usdc.SplitBase(base)
	need := req.GetNetMinor() + s.o.BufferMinor
	resp := &treasuryv1.EnsureLiquidityResponse{Ready: cents >= need, BalanceMinor: cents, RampStatus: ramp.StatusNone}
	if !resp.Ready {
		resp.ShortfallMinor = need - cents
	}
	if !s.o.Ramp {
		return resp, nil
	}
	o, err := s.rampOrder(ctx, req, date, resp)
	if err != nil {
		return nil, err
	}
	if o != nil {
		resp.RampStatus, resp.RampOrderKey = ramp.Status(o), o.IntentKey
	}
	return resp, nil
}

// rampOrder is the liquidity key's Ramp order, nil when there is none. A ready answer only reads it. A short one plans
// it, re-arms it for a new operator resume, and starts its workflow while it is in progress, even for a stored order:
// an earlier call may have stored it and then failed to start.
func (s *Service) rampOrder(ctx context.Context, req *treasuryv1.EnsureLiquidityRequest, date time.Time, resp *treasuryv1.EnsureLiquidityResponse) (*db.RampOrder, error) {
	key := ramp.Key(req.GetIntentKey())
	if resp.GetReady() {
		o, err := db.New(s.pool).GetRampOrder(ctx, key)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, internal("ensure liquidity", err)
		}
		return &o, nil
	}
	now := s.o.Clock.Now()
	o, err := ramp.Plan(ctx, s.pool, key, date, resp.GetShortfallMinor(), now)
	if err != nil {
		return nil, internal("ensure liquidity", err)
	}
	if req.GetRearm() > 0 {
		if o, _, err = ramp.Rearm(ctx, s.pool, key, req.GetRearm(), now); err != nil {
			return nil, internal("ensure liquidity", err)
		}
	}
	if !ramp.InProgress(o) {
		return &o, nil
	}
	_, err = s.wf.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: key, TaskQueue: s.o.TaskQueue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, ramp.Ramp, key)
	var running *serviceerror.WorkflowExecutionAlreadyStarted
	if err != nil && !errors.As(err, &running) {
		slog.Warn("treasury: start ramp", "intent_key", key, "err", err)
		return nil, status.Error(codes.Unavailable, "the order is stored but could not be started; retry")
	}
	return &o, nil
}

// SetRampProviderFaults replaces the mock provider's switches; it is refused for any other provider, so it can never
// reach live money.
func (s *Service) SetRampProviderFaults(_ context.Context, req *treasuryv1.SetRampProviderFaultsRequest) (*treasuryv1.SetRampProviderFaultsResponse, error) {
	if s.o.RampMock == nil {
		return nil, status.Error(codes.FailedPrecondition, "the ramp provider is not the local mock")
	}
	delay := time.Duration(req.GetDelayMs()) * time.Millisecond
	if delay > ramp.MaxDelay {
		return nil, status.Errorf(codes.InvalidArgument, "delay_ms must be at most %d", ramp.MaxDelay.Milliseconds())
	}
	s.o.RampMock.SetFaults(ramp.Faults{Delay: delay, FailNext: int(req.GetFailNext())})
	return &treasuryv1.SetRampProviderFaultsResponse{DelayMs: req.GetDelayMs(), FailNext: req.GetFailNext()}, nil
}

func transferOf(t db.Transfer) *treasuryv1.Transfer {
	return &treasuryv1.Transfer{
		IntentKey: t.IntentKey, Kind: t.Kind, From: t.FromAddress, To: t.ToAddress, AmountBase: t.AmountBase,
		Nonce: uint64(t.Nonce), TxHash: t.TxHash, Status: t.Status, Confirmations: t.Confirmations, //nolint:gosec // G115: checked non-negative by the schema
	}
}

func internal(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("treasury call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
