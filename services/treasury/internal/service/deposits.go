package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// GetDepositAddress returns the account's deposit address, creating its key in the signer ("dep:<account_id>", purpose
// DEPOSIT) on the first call. A stored address is returned without asking the signer. Two first calls at once both ask
// the signer, which is idempotent by label, and the insert keeps one row.
func (s *Service) GetDepositAddress(ctx context.Context, req *treasuryv1.GetDepositAddressRequest) (*treasuryv1.GetDepositAddressResponse, error) {
	id := req.GetAccountId()
	if id == "" || strings.Contains(id, ":") || strings.ContainsFunc(id, unicode.IsSpace) {
		return nil, status.Error(codes.InvalidArgument, "account_id must be non-empty, with no colon or whitespace")
	}
	q := db.New(s.pool)
	row, err := q.GetDepositAddress(ctx, id)
	if err == nil {
		return depositAddressOf(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal("get deposit address", err)
	}
	label := "dep:" + id
	key, err := s.o.Signer.CreateKey(ctx, &signerv1.CreateKeyRequest{Label: label, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT})
	if status.Code(err) == codes.Unavailable {
		slog.Warn("treasury: signer CreateKey", "label", label, "err", err)
		return nil, status.Error(codes.Unavailable, "the signer cannot be reached; retry")
	}
	if err != nil {
		return nil, internal("create deposit key", err)
	}
	if err := q.InsertDepositAddress(ctx, db.InsertDepositAddressParams{
		AccountID: id, LedgerAccountCode: "customer:" + id, Address: common.HexToAddress(key.GetKey().GetAddress()).Hex(),
		KeyLabel: label, Now: s.o.Clock.Now(),
	}); err != nil {
		return nil, internal("store deposit address", err)
	}
	if row, err = q.GetDepositAddress(ctx, id); err != nil {
		return nil, internal("get deposit address", err)
	}
	return depositAddressOf(row), nil
}

func depositAddressOf(r db.DepositAddress) *treasuryv1.GetDepositAddressResponse {
	return &treasuryv1.GetDepositAddressResponse{AccountId: r.AccountID, Address: r.Address, LedgerAccountCode: r.LedgerAccountCode}
}

// GetOnChainBalances reads treasury's and every deposit address's USDC at one block (0: the newest confirmed one), with
// what recon needs to compare them with the ledger exactly: the dust the ledger never holds (the sub-cent part of each
// credited deposit and the whole of each deposit under a cent), and the inflows and outflows mined at or below that
// block that the ledger does not hold yet. The sweep's own leg moves funds already counted, so it is left out.
func (s *Service) GetOnChainBalances(ctx context.Context, req *treasuryv1.GetOnChainBalancesRequest) (*treasuryv1.GetOnChainBalancesResponse, error) {
	head, err := s.chain.Head(ctx)
	if err != nil {
		return nil, chainDown("balances head", err)
	}
	block := req.GetBlockNumber()
	if block > head {
		return nil, status.Errorf(codes.InvalidArgument, "block_number %d is ahead of the chain (head %d)", block, head)
	}
	if block == 0 {
		block = transfer.ConfirmedHeight(head, s.o.Confirmations)
	}
	header, err := s.chain.BlockHeader(ctx, block)
	if err != nil {
		return nil, chainDown("balances header", err)
	}
	treasuryBase, err := s.chain.TokenBalance(ctx, s.o.Treasury, block)
	if err != nil {
		return nil, chainDown("balances treasury", err)
	}
	q := db.New(s.pool)
	addrs, err := q.ListDepositAddresses(ctx)
	if err != nil {
		return nil, internal("list deposit addresses", err)
	}
	var depositBase int64
	// shortcut: one balance call per deposit address, batch or index by block when addresses grow
	for _, a := range addrs {
		b, err := s.chain.TokenBalance(ctx, common.HexToAddress(a.Address), block)
		if err != nil {
			return nil, chainDown("balances deposit address", err)
		}
		depositBase += b
	}
	at := int64(block) //nolint:gosec // G115: a block height fits int64
	dust, err := q.SumDust(ctx, at)
	if err != nil {
		return nil, internal("sum dust", err)
	}
	deposits, err := q.ListPendingDeposits(ctx, at)
	if err != nil {
		return nil, internal("list pending deposits", err)
	}
	transfers, err := q.ListPendingTransfers(ctx, at)
	if err != nil {
		return nil, internal("list pending transfers", err)
	}
	resp := &treasuryv1.GetOnChainBalancesResponse{
		BlockNumber: block, BlockHash: header.Hash().Hex(), TreasuryAddress: s.o.Treasury.Hex(), TreasuryBase: treasuryBase,
		DepositAddressesBase: depositBase, DustBase: dust,
	}
	for _, d := range deposits {
		resp.Pending = append(resp.Pending, &treasuryv1.Pending{Kind: "deposit", Ref: sweep.Ref(d.TxHash, d.LogIndex), AmountBase: d.AmountBase})
	}
	for _, t := range transfers {
		resp.Pending = append(resp.Pending, &treasuryv1.Pending{Kind: t.Kind, Ref: t.IntentKey, AmountBase: t.AmountBase})
	}
	return resp, nil
}

func chainDown(op string, err error) error {
	slog.Warn("treasury: "+op, "err", err)
	return status.Error(codes.Unavailable, "the chain cannot be reached; retry")
}
