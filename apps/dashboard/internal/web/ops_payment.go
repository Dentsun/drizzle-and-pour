package web

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
)

// lifecycleID is what a payment's page accepts in its address: a lifecycle ID as every service writes it, nothing that
// could be a path or markup.
var lifecycleID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var errNoPayment = errors.New("no such payment")

// hop is one step of a payment's way from the card to the merchant. Amount, time and hash are empty where the step has
// none yet; Day is the business date of a step that belongs to one.
type hop struct {
	Slug, Name, Day, Time, Amount, To, Hash, HashLink, Note string
	Done                                                    bool
}

type paymentPage struct {
	Lifecycle, Account string
	Hops               []hop
}

// paymentPage is GET /ops/timeline/{lifecycle}: the payment's hops in order. An ID that is not shaped like a lifecycle
// ID or has no hold in the ledger is a 404; a service that does not answer is a notice, never a 404.
func (o *opsServer) paymentPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("lifecycle")
	if !lifecycleID.MatchString(id) {
		noPayment(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	p, err := o.payment(ctx, id)
	switch {
	case errors.Is(err, errNoPayment):
		noPayment(w, r)
	case err != nil:
		slog.Warn("dashboard: ops payment failed", "lifecycle", id, "err", err)
		render(w, r, opsShell("Payment", "/ops/timeline", outcomePanel("", serviceTrouble(err), "/ops/timeline")))
	default:
		render(w, r, opsShell("Payment", "/ops/timeline", paymentBody(p)))
	}
}

func noPayment(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	render(w, r, opsShell("Payment", "/ops/timeline", outcomePanel("", "No card payment with that ID is in the ledger.", "/ops/timeline")))
}

// payment reads each hop from the service that owns it: authorized and captured from the ledger's hold, cleared from
// pour's clearing records, settled from the batch of each day a record cleared on (its net and transaction), paid out
// from network-sim's payout of that day, reconciled from recon. The day's net and the merchant's payout cover the
// whole day, never this payment's share, and the page says so.
func (o *opsServer) payment(ctx context.Context, id string) (paymentPage, error) {
	res, err := o.Ledger.ListHolds(ctx, &ledgerv1.ListHoldsRequest{LifecycleId: id})
	if err != nil {
		return paymentPage{}, from("ledger", err)
	}
	if len(res.GetHolds()) == 0 {
		return paymentPage{}, errNoPayment
	}
	h := res.GetHolds()[0]
	now := o.now().UTC() // the ops pages say Times in UTC
	recs, err := o.Pour.ListClearingRecords(ctx, &pourv1.ListClearingRecordsRequest{LifecycleId: id})
	if err != nil {
		return paymentPage{}, from("pour", err)
	}
	posted := slices.DeleteFunc(slices.Clone(recs.GetRecords()), func(r *pourv1.ClearingRecord) bool { return r.GetStatus() != "posted" })
	slices.SortStableFunc(posted, func(a, b *pourv1.ClearingRecord) int {
		return cmp.Or(cmp.Compare(a.GetBusinessDate(), b.GetBusinessDate()), cmp.Compare(a.GetSeq(), b.GetSeq()))
	})

	authorized := hop{Slug: "authorized", Name: "Authorized", Done: true, Amount: FormatMoney(h.GetAuthorizedMinor(), "USD"), Time: when(h.GetCreatedAt().AsTime(), now)}
	switch h.GetStatus() {
	case ledgerv1.HoldStatus_HOLD_STATUS_REVERSED:
		authorized.Note = "Reversed: the hold was released without a capture."
	case ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED:
		authorized.Note = "Expired: the hold ran out without a capture."
	}
	captured := hop{Slug: "captured", Name: "Captured", Done: h.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED}
	if captured.Done {
		captured.Amount, captured.Time = FormatMoney(h.GetCapturedMinor(), "USD"), when(h.GetUpdatedAt().AsTime(), now)
	}
	p := paymentPage{Lifecycle: id, Account: h.GetAccountId(), Hops: []hop{authorized, captured}}

	if len(posted) == 0 {
		p.Hops = append(p.Hops,
			hop{Slug: "cleared", Name: "Cleared", Note: "The network has not cleared this payment yet."},
			hop{Slug: "settled", Name: "Settled to the network", Note: "Waits for the payment to clear."},
			hop{Slug: "paid-out", Name: "Paid out to the merchant", Note: "Waits for the payment to clear."},
			hop{Slug: "reconciled", Name: "Reconciled", Note: "Waits for the payment to clear."})
		return p, nil
	}

	days := dayStages{o: o, batches: map[string]*pourv1.Batch{}, runs: map[string]bool{}}
	pay := payoutLookup{id: id}
	for i := 0; i < len(posted); {
		date := posted[i].GetBusinessDate()
		for ; i < len(posted) && posted[i].GetBusinessDate() == date; i++ {
			p.Hops = append(p.Hops, clearedHop(posted[i]))
		}
		batch, err := days.batch(ctx, date)
		if err != nil {
			return paymentPage{}, err
		}
		settled := batch.GetStatus() == "settled"
		reconciled, err := days.reconciled(ctx, date, id)
		if err != nil {
			return paymentPage{}, err
		}
		p.Hops = append(p.Hops, o.settledHop(batch, date, now), pay.hop(ctx, o, date, settled, now), hop{
			Slug: "reconciled", Name: "Reconciled", Day: date, Done: reconciled,
			Note: ifNot(reconciled, "Not reconciled yet: recon has not run for the day, or an open exception names this payment."),
		})
	}
	return p, nil
}

func ifNot(ok bool, s string) string {
	if ok {
		return ""
	}
	return s
}

func clearedHop(r *pourv1.ClearingRecord) hop {
	if r.GetKind() == "refund" {
		return hop{Slug: "refunded", Name: "Refunded", Day: r.GetBusinessDate(), Done: true, Amount: FormatMoney(r.GetAmountMinor(), "USD"),
			Note: "The refund cleared and was taken from the merchant in that day's net and payout."}
	}
	return hop{Slug: "cleared", Name: "Cleared", Day: r.GetBusinessDate(), Done: true, Amount: FormatMoney(r.GetAmountMinor(), "USD")}
}

// settledHop is the day's settlement to the network: pour's batch net and the transfer's hash, which shows as soon as
// pour has signed one though the hop is done only once the day is settled.
func (o *opsServer) settledHop(b *pourv1.Batch, date string, now time.Time) hop {
	h := hop{Slug: "settled", Name: "Settled to the network", Day: date, Done: b.GetStatus() == "settled"}
	switch {
	case b == nil:
		h.Note = "Pour has no batch for this day yet."
		return h
	case !h.Done:
		h.Note = "The day is " + b.GetStatus() + "."
	default:
		h.Time = when(b.GetUpdatedAt().AsTime(), now)
		h.Note = "The amount is the whole day's net for every payment cleared that day, not this payment's share."
	}
	h.Amount, h.Hash, h.HashLink = FormatMoney(b.GetNetMinor(), "USD"), b.GetTxHash(), o.txLink(b.GetTxHash())
	return h
}

// payoutLookup asks network-sim once per page, whatever the number of days, and remembers a failure.
type payoutLookup struct {
	id      string
	asked   bool
	payouts []ops.Payout
	err     error
}

func (l *payoutLookup) hop(ctx context.Context, o *opsServer, date string, settled bool, now time.Time) hop {
	h := hop{Slug: "paid-out", Name: "Paid out to the merchant", Day: date}
	switch {
	case o.Network == nil:
		h.Note = "The dashboard is not connected to network-sim, so payouts are not shown."
		return h
	case !settled:
		h.Note = "Waits for the day to settle."
		return h
	}
	if !l.asked {
		l.asked = true
		l.payouts, l.err = o.Network.PayoutsOf(ctx, l.id)
		if l.err != nil {
			slog.Warn("dashboard: network-sim payouts failed", "lifecycle", l.id, "err", l.err)
		}
	}
	if l.err != nil {
		h.Note = "network-sim did not answer, so the payout is not known."
		return h
	}
	i := slices.IndexFunc(l.payouts, func(p ops.Payout) bool { return p.BusinessDate == date })
	if i < 0 {
		h.Note = "No payout is recorded for this day yet."
		return h
	}
	p := l.payouts[i]
	h.Amount, h.To, h.Hash, h.HashLink = FormatMoney(p.PayoutMinor, p.Currency), p.PayoutAddress, p.TxHash, o.txLink(p.TxHash)
	h.Done = p.Status == "confirmed"
	switch p.Status {
	case "confirmed":
		h.Time = when(p.UpdatedAt, now)
		h.Note = "The amount is the merchant's payout for the whole day, covering every payment that merchant had cleared on it, not this payment alone."
	case "pending":
		h.Note = "The payout is stored and being signed."
	case "sent":
		h.Note = "The transfer is sent and waiting for confirmation."
	case "reverted":
		h.Note = "The transfer reverted on chain."
	case "no_address":
		h.Note = "The merchant has no payout address, so nothing was sent."
	case "nothing_due":
		h.Note = "The merchant was owed nothing: nothing was due after refunds, interchange and the fee."
	}
	return h
}

// hopWhen is the caption of a done hop: its time and its business date, whichever it has.
func hopWhen(h hop) string {
	switch {
	case h.Time != "" && h.Day != "":
		return h.Time + " · " + h.Day
	case h.Time != "":
		return h.Time
	}
	return h.Day
}

func hopDay(h hop) string {
	if h.Day == "" {
		return ""
	}
	return " · " + h.Day
}
