package cli

import (
	"context"
	"flag"
	"fmt"
	"math"
	"strings"
	"time"

	"google.golang.org/grpc"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
)

// PourOps is the part of pour's gRPC client that the operator's day commands use.
type PourOps interface {
	ResumeDay(ctx context.Context, in *pourv1.ResumeDayRequest, opts ...grpc.CallOption) (*pourv1.ResumeDayResponse, error)
	GetBatch(ctx context.Context, in *pourv1.GetBatchRequest, opts ...grpc.CallOption) (*pourv1.GetBatchResponse, error)
	RetrySettlement(ctx context.Context, in *pourv1.RetrySettlementRequest, opts ...grpc.CallOption) (*pourv1.RetrySettlementResponse, error)
	ResolveUnverified(ctx context.Context, in *pourv1.ResolveUnverifiedRequest, opts ...grpc.CallOption) (*pourv1.ResolveUnverifiedResponse, error)
}

// Treasury is the part of treasury's gRPC client that the operator commands use.
type Treasury interface {
	GetDepositAddress(ctx context.Context, in *treasuryv1.GetDepositAddressRequest, opts ...grpc.CallOption) (*treasuryv1.GetDepositAddressResponse, error)
	GetOnChainBalances(ctx context.Context, in *treasuryv1.GetOnChainBalancesRequest, opts ...grpc.CallOption) (*treasuryv1.GetOnChainBalancesResponse, error)
	SetRampProviderFaults(ctx context.Context, in *treasuryv1.SetRampProviderFaultsRequest, opts ...grpc.CallOption) (*treasuryv1.SetRampProviderFaultsResponse, error)
}

// Recon is the part of recon's gRPC client that the operator commands use.
type Recon interface {
	ListExceptions(ctx context.Context, in *reconv1.ListExceptionsRequest, opts ...grpc.CallOption) (*reconv1.ListExceptionsResponse, error)
	ResolveException(ctx context.Context, in *reconv1.ResolveExceptionRequest, opts ...grpc.CallOption) (*reconv1.ResolveExceptionResponse, error)
}

// callTimeout bounds one unary call: the gRPC connection is lazy, so a service that is down would otherwise hang the command.
const callTimeout = 30 * time.Second

func (a *app) depositAddress(ctx context.Context, args []string) error {
	var account string
	if _, err := flags("deposit-address", args, []string{"account"}, func(fs *flag.FlagSet) { fs.StringVar(&account, "account", "", "") }); err != nil {
		return err
	}
	tr, closeTreasury, err := a.DialTreasury(a.treasuryTarget)
	if err != nil {
		return fmt.Errorf("treasury %s: %w", a.treasuryTarget, err)
	}
	defer func() { _ = closeTreasury() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	// treasury keys the address by the account ID, so a repeat returns the same address.
	res, err := tr.GetDepositAddress(ctx, &treasuryv1.GetDepositAddressRequest{AccountId: account})
	if err != nil {
		return err
	}
	a.printf("address %s\nledger_account_code %s\n", res.GetAddress(), res.GetLedgerAccountCode())
	return nil
}

func (a *app) treasuryBalances(ctx context.Context, args []string) error {
	if _, err := flags("treasury balances", args, nil, func(*flag.FlagSet) {}); err != nil {
		return err
	}
	b, err := a.balances(ctx)
	if err != nil {
		return err
	}
	a.printf("treasury_address %s\nblock_number %d\ntreasury_base %d\ntreasury_usdc %s\ndeposit_addresses_base %d\ndust_base %d\n",
		b.GetTreasuryAddress(), b.GetBlockNumber(), b.GetTreasuryBase(), formatUSDC(b.GetTreasuryBase()), b.GetDepositAddressesBase(), b.GetDustBase())
	for _, p := range b.GetPending() {
		a.printf("pending %s %s %d\n", p.GetKind(), p.GetRef(), p.GetAmountBase())
	}
	return nil
}

// balances reads treasury's balances at its newest block with 10 confirmations.
func (a *app) balances(ctx context.Context) (*treasuryv1.GetOnChainBalancesResponse, error) {
	tr, closeTreasury, err := a.DialTreasury(a.treasuryTarget)
	if err != nil {
		return nil, fmt.Errorf("treasury %s: %w", a.treasuryTarget, err)
	}
	defer func() { _ = closeTreasury() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return tr.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
}

// rampFaults replaces the mock ramp provider's switches: a flag left out is off.
func (a *app) rampFaults(ctx context.Context, args []string) error {
	var delayMS, failNext uint
	if _, err := flags("treasury ramp-faults", args, nil, func(fs *flag.FlagSet) {
		fs.UintVar(&delayMS, "delay-ms", 0, "")
		fs.UintVar(&failNext, "fail-next", 0, "")
	}); err != nil {
		return err
	}
	if delayMS > math.MaxUint32 || failNext > math.MaxUint32 {
		return usageError{"treasury ramp-faults: --delay-ms and --fail-next must fit in 32 bits"}
	}
	tr, closeTreasury, err := a.DialTreasury(a.treasuryTarget)
	if err != nil {
		return fmt.Errorf("treasury %s: %w", a.treasuryTarget, err)
	}
	defer func() { _ = closeTreasury() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := tr.SetRampProviderFaults(ctx, &treasuryv1.SetRampProviderFaultsRequest{DelayMs: uint32(delayMS), FailNext: uint32(failNext)})
	if err != nil {
		return err
	}
	a.printf("delay_ms %d\nfail_next %d\n", res.GetDelayMs(), res.GetFailNext())
	return nil
}

// formatUSDC writes 6-decimal base units as a decimal string without going through a float.
func formatUSDC(base int64) string {
	sign := ""
	if base < 0 {
		sign, base = "-", -base
	}
	return fmt.Sprintf("%s%d.%06d", sign, base/1_000_000, base%1_000_000)
}

func (a *app) resumeDay(ctx context.Context, args []string) error {
	var date string
	if _, err := flags("resume-day", args, []string{"date"}, func(fs *flag.FlagSet) { fs.StringVar(&date, "date", "", "") }); err != nil {
		return err
	}
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return usageError{"resume-day: --date must be YYYY-MM-DD"}
	}
	pour, closePour, err := a.DialPourOps(a.pourTarget)
	if err != nil {
		return fmt.Errorf("pour %s: %w", a.pourTarget, err)
	}
	defer func() { _ = closePour() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	// ResumeDay takes no key: pour's contract makes a repeat send another signal and change nothing more.
	res, err := pour.ResumeDay(ctx, &pourv1.ResumeDayRequest{BusinessDate: date})
	if err != nil {
		return err
	}
	b := res.GetBatch()
	a.printf("business_date %s status %s block_reason %s\n", b.GetBusinessDate(), b.GetStatus(), b.GetBlockReason())
	return nil
}

// dayNote parses the --date and --note flags the settlement recovery commands share.
func dayNote(cmd string, args []string) (date, note string, err error) {
	if _, err := flags(cmd, args, []string{"date", "note"}, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "")
		fs.StringVar(&note, "note", "", "")
	}); err != nil {
		return "", "", err
	}
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return "", "", usageError{cmd + ": --date must be YYYY-MM-DD"}
	}
	if strings.TrimSpace(note) == "" {
		return "", "", usageError{cmd + ": --note must say why"}
	}
	return date, note, nil
}

func (a *app) retrySettlement(ctx context.Context, args []string) error {
	date, note, err := dayNote("retry-settlement", args)
	if err != nil {
		return err
	}
	pour, closePour, err := a.DialPourOps(a.pourTarget)
	if err != nil {
		return fmt.Errorf("pour %s: %w", a.pourTarget, err)
	}
	defer func() { _ = closePour() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	b, err := pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
	if err != nil {
		return err
	}
	_, n, ok := settlementkey.Parse(b.GetBatch().GetTransferIntentKey())
	if !ok {
		return fmt.Errorf("business date %s has no settlement transfer to retry", date)
	}
	// The key is the next retry after the batch's current intent, so running the command again after a success asks
	// for one more and pour refuses it, rather than paying the day twice.
	res, err := pour.RetrySettlement(ctx, &pourv1.RetrySettlementRequest{
		BusinessDate: date, Note: note, IdempotencyKey: settlementkey.RetryKey(date, n+1),
	})
	if err != nil {
		return err
	}
	batch := res.GetBatch()
	a.printf("business_date %s status %s transfer_intent_key %s\n", batch.GetBusinessDate(), batch.GetStatus(), batch.GetTransferIntentKey())
	return nil
}

func (a *app) resolveUnverified(ctx context.Context, args []string) error {
	date, note, err := dayNote("resolve-unverified", args)
	if err != nil {
		return err
	}
	pour, closePour, err := a.DialPourOps(a.pourTarget)
	if err != nil {
		return fmt.Errorf("pour %s: %w", a.pourTarget, err)
	}
	defer func() { _ = closePour() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := pour.ResolveUnverified(ctx, &pourv1.ResolveUnverifiedRequest{
		BusinessDate: date, Note: note, IdempotencyKey: settlementkey.ResolveUnverifiedKey(date, note),
	})
	if err != nil {
		return err
	}
	b := res.GetBatch()
	a.printf("business_date %s status %s block_reason %s transfer_status %s cancel_intent_key %s\n",
		b.GetBusinessDate(), b.GetStatus(), b.GetBlockReason(), res.GetTransferStatus(), res.GetCancelIntentKey())
	return nil
}

func (a *app) exceptions(ctx context.Context, args []string) error {
	var date string
	var open bool
	if _, err := flags("exceptions", args, nil, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "")
		fs.BoolVar(&open, "open", false, "")
	}); err != nil {
		return err
	}
	if _, err := time.Parse(time.DateOnly, date); date != "" && err != nil {
		return usageError{"exceptions: --date must be YYYY-MM-DD"}
	}
	req := &reconv1.ListExceptionsRequest{BusinessDate: date}
	if open {
		req.Status = "open"
	}
	rc, closeRecon, err := a.DialRecon(a.reconTarget)
	if err != nil {
		return fmt.Errorf("recon %s: %w", a.reconTarget, err)
	}
	defer func() { _ = closeRecon() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := rc.ListExceptions(ctx, req)
	if err != nil {
		return err
	}
	for _, e := range res.GetExceptions() {
		a.printf("%s %s %s %s ref=%q %s\n", e.GetId(), e.GetBusinessDate(), e.GetType(), e.GetStatus(), e.GetRef(), e.GetDetail())
	}
	a.printf("exceptions %d\n", len(res.GetExceptions()))
	return nil
}

func (a *app) resolve(ctx context.Context, args []string) error {
	var id, note string
	if _, err := flags("resolve", args, []string{"id", "note"}, func(fs *flag.FlagSet) {
		fs.StringVar(&id, "id", "", "")
		fs.StringVar(&note, "note", "", "")
	}); err != nil {
		return err
	}
	if strings.TrimSpace(note) == "" {
		return usageError{"resolve: --note must say what was done"}
	}
	rc, closeRecon, err := a.DialRecon(a.reconTarget)
	if err != nil {
		return fmt.Errorf("recon %s: %w", a.reconTarget, err)
	}
	defer func() { _ = closeRecon() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	// The key comes from the input: the same id and note replay the stored resolution, and another note on a resolved
	// exception is recon's FailedPrecondition rather than a silent overwrite.
	res, err := rc.ResolveException(ctx, &reconv1.ResolveExceptionRequest{Id: id, Note: note, IdempotencyKey: settlementkey.ResolveExceptionKey(id, note)})
	if err != nil {
		return err
	}
	a.printf("exception_id %s\nstatus %s\n", res.GetException().GetId(), res.GetException().GetStatus())
	return nil
}
