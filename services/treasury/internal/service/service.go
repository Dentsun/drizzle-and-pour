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

// EnsureLiquidity compares treasury's whole cents of USDC at the newest final block with the net plus the buffer. It
// moves no money.
func (s *Service) EnsureLiquidity(ctx context.Context, req *treasuryv1.EnsureLiquidityRequest) (*treasuryv1.EnsureLiquidityResponse, error) {
	date, ok := strings.CutPrefix(req.GetIntentKey(), "liq:")
	if _, err := time.Parse("2006-01-02", date); !ok || err != nil {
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
	resp := &treasuryv1.EnsureLiquidityResponse{Ready: cents >= need, BalanceMinor: cents}
	if !resp.Ready {
		resp.ShortfallMinor = need - cents
	}
	return resp, nil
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
