package dayclose

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

// Block reasons stored on a blocked batch.
const (
	reasonUnknownCard        = "unknown_card"
	reasonAdviceMismatch     = "advice_mismatch"
	reasonLiquidityShortfall = "liquidity_shortfall"
	reasonTransferFailed     = "transfer_failed"
	reasonTransferUnverified = "transfer_unverified"
	reasonTransferCancelled  = "transfer_cancelled"
)

// Net is ComputeNet's outcome: the day's net, or Blocked when a record's card is unknown.
type Net struct {
	NetMinor int64
	Blocked  bool
}

// Advice is the network's settlement advice for the day and whether its net matches the computed one.
type Advice struct {
	NetMinor          int64
	SettlementAddress string
	Matches           bool
}

// ErrTypeRampFailed is EnsureLiquidity's non-retryable error when treasury's Ramp order for the shortfall failed; the
// close waits for an operator's resume, which re-arms the order.
const ErrTypeRampFailed = "ramp_failed"

// exceptionRampFailed is the settlement.exception type of a failed Ramp order.
const exceptionRampFailed = "ramp_failed"

// LiquidityInput asks whether treasury holds the day's net; Key is liq:<date>. Rearm is how many times an operator
// resumed the close after a failed Ramp order; treasury re-arms the order once per new value.
type LiquidityInput struct {
	Key, BusinessDate string
	NetMinor          int64
	Rearm             int32
}

// SendInput is the day's settlement transfer; Key is settlement:<date>, or settlement:<date>:<n> after an operator's
// retry.
type SendInput struct {
	Key, BusinessDate, To string
	NetMinor              int64
}

// TransferInput names the settlement transfer to wait for.
type TransferInput struct {
	Key, BusinessDate string
}

// TransferResult is how the settlement transfer ended: confirmed with its hash, Failed (reverted), Cancelled (refused,
// or cancelled by an operator), or Unverified (treasury cannot check its result).
type TransferResult struct {
	TxHash     string
	Failed     bool
	Unverified bool
	Cancelled  bool
}

// PostInput is the settlement's ledger posting; Key is stl:<date>.
type PostInput struct {
	Key, BusinessDate string
	NetMinor          int64
	IntentKey, TxHash string
}

// ConfirmInput asks network-sim whether it saw the day's payment. Since is the workflow time the wait began.
type ConfirmInput struct {
	BusinessDate string
	Since        time.Time
}

// ReconInput runs recon for the day; Key is recon:<date>.
type ReconInput struct {
	Key, BusinessDate string
}

// ReopenUnknownCards sets the file's unknown_card records back to pending, so PostRecords tries their cards again after
// a resume. The batch stays blocked until ComputeNet computes it.
func (a *Activities) ReopenUnknownCards(ctx context.Context, ref FileRef) error {
	fileID, err := uuid.Parse(ref.FileID)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("file ID must be a UUID", "bad_file_id", nil)
	}
	_, err = db.New(a.Pool).ReopenUnknownCards(ctx, db.ReopenUnknownCardsParams{FileID: fileID, Now: a.Clock.Now()})
	return err
}

// CheckAdvice fetches network-sim's settlement advice (any answer but 200 is retryable: 404 until the date is cut) and
// stores its net on the batch. A mismatch blocks the batch; only the call that blocks it publishes settlement.blocked
// and settlement.exception (advice_mismatch). A match clears an earlier mismatch block.
func (a *Activities) CheckAdvice(ctx context.Context, businessDate string) (Advice, error) {
	date, err := parseBusinessDate(businessDate)
	if err != nil {
		return Advice{}, err
	}
	var body struct {
		NetMinor          int64  `json:"net_minor"`
		SettlementAddress string `json:"settlement_address"`
	}
	if err := a.getJSON(ctx, "/v1/settlement-advice/"+businessDate, &body); err != nil {
		return Advice{}, err
	}
	now := a.Clock.Now()
	var advice Advice
	err = a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		net, err := q.SetAdvice(ctx, db.SetAdviceParams{AdviceNetMinor: body.NetMinor, Now: now, BusinessDate: date})
		if err != nil {
			return err
		}
		advice = Advice{NetMinor: body.NetMinor, SettlementAddress: body.SettlementAddress, Matches: net == body.NetMinor}
		if advice.Matches {
			return nil
		}
		blocked, err := a.block(ctx, tx, businessDate, reasonAdviceMismatch, now)
		if err != nil || !blocked {
			return err
		}
		return publish(ctx, tx, businessDate, "settlement.exception", now, &eventsv1.SettlementException{
			BusinessDate: businessDate, Type: reasonAdviceMismatch, ExpectedMinor: net, ActualMinor: body.NetMinor,
		})
	})
	return advice, err
}

// EnsureLiquidity asks treasury whether it holds the net plus its buffer. While treasury's Ramp order for the shortfall
// is in progress, the call fails retryably and blocks nothing: the ramp is working. When the order failed, the batch is
// blocked (liquidity_shortfall) and the call fails non-retryably with ErrTypeRampFailed; only the call that blocks it
// publishes settlement.blocked and settlement.exception{ramp_failed}. Without an order (or with a completed one while
// still short), the batch is blocked (liquidity_shortfall) and the call fails retryably; only the call that blocks it
// publishes settlement.blocked and settlement.exception. The block clears when the transfer is requested.
func (a *Activities) EnsureLiquidity(ctx context.Context, in LiquidityInput) error {
	resp, err := a.Treasury.EnsureLiquidity(ctx, &treasuryv1.EnsureLiquidityRequest{IntentKey: in.Key, NetMinor: in.NetMinor, Rearm: in.Rearm})
	if err != nil {
		return fmt.Errorf("ensure liquidity %s: %w", in.Key, err)
	}
	switch {
	case resp.GetReady():
		return nil
	case resp.GetRampStatus() == "pending":
		return fmt.Errorf("%s: treasury's ramp order %s is in progress, %d short", in.Key, resp.GetRampOrderKey(), resp.GetShortfallMinor())
	case resp.GetRampStatus() == "failed":
		return a.rampFailed(ctx, in, resp)
	}
	now := a.Clock.Now()
	err = a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		blocked, err := a.block(ctx, tx, in.BusinessDate, reasonLiquidityShortfall, now)
		if err != nil || !blocked {
			return err
		}
		return publish(ctx, tx, in.BusinessDate, "settlement.exception", now, &eventsv1.SettlementException{
			BusinessDate: in.BusinessDate, Type: reasonLiquidityShortfall,
			ExpectedMinor: resp.GetBalanceMinor() + resp.GetShortfallMinor(), ActualMinor: resp.GetBalanceMinor(),
		})
	})
	if err != nil {
		return err
	}
	return fmt.Errorf("%s: treasury holds %d cents, %d short", in.Key, resp.GetBalanceMinor(), resp.GetShortfallMinor())
}

// rampFailed blocks the batch for a failed Ramp order; the call that blocks it publishes ramp_failed. The batch stays
// blocked across the operator's re-arm, so the exception is published once per block.
func (a *Activities) rampFailed(ctx context.Context, in LiquidityInput, resp *treasuryv1.EnsureLiquidityResponse) error {
	now := a.Clock.Now()
	err := a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		blocked, err := a.block(ctx, tx, in.BusinessDate, reasonLiquidityShortfall, now)
		if err != nil || !blocked {
			return err
		}
		return publish(ctx, tx, in.BusinessDate, "settlement.exception", now, &eventsv1.SettlementException{
			BusinessDate: in.BusinessDate, Type: exceptionRampFailed, ExpectedMinor: resp.GetShortfallMinor(), ActualMinor: 0,
		})
	})
	if err != nil {
		return err
	}
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf("%s: treasury's ramp order %s failed, %d short", in.Key, resp.GetRampOrderKey(),
		resp.GetShortfallMinor()), ErrTypeRampFailed, nil)
}

// SendSettlement asks treasury for the day's transfer under in.Key and marks the batch settling. A repeat returns the
// same transfer (INV-7). FailedPrecondition (the key already names another amount or recipient, or another intent of
// the day can still confirm) is a bug, never a reason for a second intent, so it does not retry.
func (a *Activities) SendSettlement(ctx context.Context, in SendInput) error {
	date, err := parseBusinessDate(in.BusinessDate)
	if err != nil {
		return err
	}
	resp, err := a.Treasury.SendSettlement(ctx, &treasuryv1.SendSettlementRequest{IntentKey: in.Key, ToAddress: in.To, AmountMinor: in.NetMinor})
	if status.Code(err) == codes.FailedPrecondition {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("treasury refused %s: %s", in.Key, status.Convert(err).Message()), "settlement_conflict", nil)
	}
	if err != nil {
		return fmt.Errorf("send settlement %s: %w", in.Key, err)
	}
	_, err = db.New(a.Pool).MarkSettling(ctx, db.MarkSettlingParams{
		TransferIntentKey: &in.Key, TxHash: nonEmpty(resp.GetTransfer().GetTxHash()), Now: a.Clock.Now(), BusinessDate: date,
	})
	return err
}

// WaitTransfer polls treasury until the settlement transfer ends: confirmed returns its hash, failed returns Failed,
// cancelled returns Cancelled, unverified returns Unverified. Anything else, NotFound and an operator's cancelling
// included, fails retryably. The batch gets the transfer's hash as soon as there is one.
func (a *Activities) WaitTransfer(ctx context.Context, in TransferInput) (TransferResult, error) {
	date, err := parseBusinessDate(in.BusinessDate)
	if err != nil {
		return TransferResult{}, err
	}
	resp, err := a.Treasury.GetTransfer(ctx, &treasuryv1.GetTransferRequest{IntentKey: in.Key})
	if err != nil {
		return TransferResult{}, fmt.Errorf("get transfer %s: %w", in.Key, err)
	}
	t := resp.GetTransfer()
	if t.GetTxHash() != "" {
		if err := db.New(a.Pool).SetTxHash(ctx, db.SetTxHashParams{TxHash: nonEmpty(t.GetTxHash()), Now: a.Clock.Now(), BusinessDate: date}); err != nil {
			return TransferResult{}, err
		}
	}
	switch t.GetStatus() {
	case "confirmed":
		return TransferResult{TxHash: t.GetTxHash()}, nil
	case "failed":
		return TransferResult{Failed: true}, nil
	case "cancelled":
		return TransferResult{Cancelled: true}, nil
	case "unverified":
		return TransferResult{Unverified: true}, nil
	}
	return TransferResult{}, fmt.Errorf("transfer %s is %s, not confirmed yet", in.Key, t.GetStatus())
}

// BlockTransferFailed blocks the batch (transfer_failed); only the call that blocks it publishes settlement.blocked.
func (a *Activities) BlockTransferFailed(ctx context.Context, businessDate string) error {
	if _, err := parseBusinessDate(businessDate); err != nil {
		return err
	}
	now := a.Clock.Now()
	return a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		_, err := a.block(ctx, tx, businessDate, reasonTransferFailed, now)
		return err
	})
}

// BlockTransferUnverified blocks the batch (transfer_unverified); only the call that blocks it publishes
// settlement.blocked.
func (a *Activities) BlockTransferUnverified(ctx context.Context, businessDate string) error {
	if _, err := parseBusinessDate(businessDate); err != nil {
		return err
	}
	now := a.Clock.Now()
	return a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		_, err := a.block(ctx, tx, businessDate, reasonTransferUnverified, now)
		return err
	})
}

// BlockTransferCancelled blocks the batch (transfer_cancelled); only the call that blocks it publishes
// settlement.blocked.
func (a *Activities) BlockTransferCancelled(ctx context.Context, businessDate string) error {
	if _, err := parseBusinessDate(businessDate); err != nil {
		return err
	}
	now := a.Clock.Now()
	return a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		_, err := a.block(ctx, tx, businessDate, reasonTransferCancelled, now)
		return err
	})
}

// PostSettlement posts the paid net under stl:<date> (debit network_payable, credit treasury_usdc, the transfer in the
// reference), then marks the batch settled. Only the call that settles it publishes settlement.confirmed; the ledger key
// makes a repeat one transaction.
func (a *Activities) PostSettlement(ctx context.Context, in PostInput) error {
	date, err := parseBusinessDate(in.BusinessDate)
	if err != nil {
		return err
	}
	reference, err := structpb.NewStruct(map[string]any{"transfer_intent_key": in.IntentKey, "tx_hash": in.TxHash})
	if err != nil {
		return err
	}
	if _, err := a.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: in.Key, Type: "settlement", BusinessDate: in.BusinessDate, Reference: reference,
		Entries: []*ledgerv1.Entry{
			{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: in.NetMinor},
			{AccountCode: "treasury_usdc", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: in.NetMinor},
		},
	}); err != nil {
		return fmt.Errorf("post settlement %s: %w", in.Key, err)
	}
	now := a.Clock.Now()
	return a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		n, err := q.MarkSettled(ctx, db.MarkSettledParams{TxHash: &in.TxHash, Now: now, BusinessDate: date})
		if err != nil || n == 0 {
			return err
		}
		return publish(ctx, tx, in.BusinessDate, "settlement.confirmed", now, &eventsv1.SettlementConfirmed{
			BusinessDate: in.BusinessDate, NetMinor: in.NetMinor, TransferIntentKey: in.IntentKey, TxHash: in.TxHash,
		})
	})
}

// FinishWithoutTransfer settles a zero-net day: nothing is paid, posted or published.
func (a *Activities) FinishWithoutTransfer(ctx context.Context, businessDate string) error {
	date, err := parseBusinessDate(businessDate)
	if err != nil {
		return err
	}
	_, err = db.New(a.Pool).MarkSettledNoTransfer(ctx, db.MarkSettledNoTransferParams{Now: a.Clock.Now(), BusinessDate: date})
	return err
}

// MarkReceivable records a negative-net day: the network owes Drizzle. Nothing is collected.
func (a *Activities) MarkReceivable(ctx context.Context, businessDate string) error {
	date, err := parseBusinessDate(businessDate)
	if err != nil {
		return err
	}
	_, err = db.New(a.Pool).MarkReceivable(ctx, db.MarkReceivableParams{Now: a.Clock.Now(), BusinessDate: date})
	return err
}

// ConfirmSettled asks network-sim whether it saw the day's payment (GET /v1/settlements/{date}). Settled returns true.
// Anything else fails retryably until Since plus NetworkConfirmTimeout; after that it publishes
// settlement.exception (network_unconfirmed) and returns false, and the close goes on. A reply lost after that commit
// publishes the exception again on the retry; recon keeps one exception per date, type and ref.
func (a *Activities) ConfirmSettled(ctx context.Context, in ConfirmInput) (bool, error) {
	if _, err := parseBusinessDate(in.BusinessDate); err != nil {
		return false, err
	}
	var body struct {
		Settled bool `json:"settled"`
	}
	err := a.getJSON(ctx, "/v1/settlements/"+in.BusinessDate, &body)
	if err == nil && body.Settled {
		return true, nil
	}
	if a.Clock.Now().Before(in.Since.Add(a.NetworkConfirmTimeout)) {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("network-sim has not confirmed the settlement of %s yet", in.BusinessDate)
	}
	now := a.Clock.Now()
	return false, a.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		return publish(ctx, tx, in.BusinessDate, "settlement.exception", now, &eventsv1.SettlementException{
			BusinessDate: in.BusinessDate, Type: "network_unconfirmed",
		})
	})
}

// RunRecon reconciles the day under recon:<date>; any error retries.
func (a *Activities) RunRecon(ctx context.Context, in ReconInput) error {
	if _, err := a.Recon.Run(ctx, &reconv1.RunRequest{BusinessDate: in.BusinessDate, IdempotencyKey: in.Key}); err != nil {
		return fmt.Errorf("recon %s: %w", in.Key, err)
	}
	return nil
}

// block sets the batch blocked for reason in tx and reports whether this call changed it; only then is
// settlement.blocked inserted, so a repeated block publishes nothing.
func (a *Activities) block(ctx context.Context, tx pgx.Tx, businessDate, reason string, now time.Time) (bool, error) {
	date, err := parseBusinessDate(businessDate)
	if err != nil {
		return false, err
	}
	n, err := db.New(tx).BlockBatch(ctx, db.BlockBatchParams{
		BusinessDate: date, BlockReason: &reason, RunID: activity.GetInfo(ctx).WorkflowExecution.RunID, Now: now,
	})
	if err != nil || n == 0 {
		return false, err
	}
	ev, err := blockedEvent(ctx, businessDate, reason, now)
	if err != nil {
		return false, err
	}
	return true, outbox.Insert(ctx, tx, ev)
}

// blockedEvent is the settlement.blocked event of a block.
func blockedEvent(ctx context.Context, businessDate, reason string, now time.Time) (outbox.Event, error) {
	return outbox.Enveloped("settlement", businessDate, "settlement.blocked", now, otel.Traceparent(ctx),
		&eventsv1.SettlementBlocked{BusinessDate: businessDate, Reason: reason})
}

func publish(ctx context.Context, tx pgx.Tx, businessDate, eventType string, now time.Time, msg proto.Message) error {
	ev, err := outbox.Enveloped("settlement", businessDate, eventType, now, otel.Traceparent(ctx), msg)
	if err != nil {
		return err
	}
	return outbox.Insert(ctx, tx, ev)
}

func (a *Activities) inTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx, db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// getJSON GETs a network-sim path and decodes a 200 answer into out.
func (a *Activities) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.NetworkSimURL+path, nil)
	if err != nil {
		return err
	}
	return a.doJSON(req, out)
}

// doJSON sends req to network-sim and decodes a 200 answer into out. Any other answer is an error that names the
// status, never the body.
func (a *Activities) doJSON(req *http.Request, out any) error {
	op := req.Method + " " + req.URL.Path
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: network-sim answered %d", op, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("%s: the reply is not the expected JSON", op)
	}
	return nil
}

func parseBusinessDate(s string) (time.Time, error) {
	d, err := time.Parse(dateLayout, s)
	if err != nil {
		return time.Time{}, temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	return d, nil
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
