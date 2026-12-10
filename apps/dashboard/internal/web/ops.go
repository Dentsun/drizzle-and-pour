package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
)

const (
	opsDaysPath = "/ops/days"
	// opsDaysShown is how many business dates the days page lists: the newest from opsDaysShown-1 days back on.
	opsDaysShown = 30
	// opsDaysRange is how many days past its first date the page asks pour for: the most ListBatches allows.
	opsDaysRange = 366
	// holdPages bounds the hold aging read to 5 pages of 200 active holds.
	holdPages     = 5
	holdPageSize  = 200
	timelineShown = 50
	// noteMax matches the note inputs' maxlength; the server holds it too, since the note is logged and forwarded.
	noteMax = 500
)

var txHash = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)

var errStale = errors.New("stale")

type opsServer struct {
	ops.Clients
	explorer string
	now      func() time.Time
	once     ops.Once
}

// addOps adds the ops view to mux: every /ops route behind basic auth when auth is set, through page (the cross-origin
// check and the security headers). It fails on an auth value without a user and a password or a bad explorer URL.
func addOps(mux *http.ServeMux, page func(string, http.HandlerFunc), c ops.Clients, auth, explorer string, now func() time.Time) error {
	gate, err := basicAuth(auth)
	if err != nil {
		return err
	}
	if explorer != "" {
		if u, err := url.Parse(explorer); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("web: the explorer URL %q is not an http(s) URL", explorer)
		}
	}
	o := &opsServer{Clients: c, explorer: strings.TrimRight(explorer, "/"), now: now, once: ops.Once{Now: now}}
	route := func(pattern string, h http.HandlerFunc) { page(pattern, gate(h)) }
	route("GET /ops", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, opsDaysPath, http.StatusSeeOther) })
	route("GET "+opsDaysPath, o.view("Days", opsDaysPath, o.days))
	route("POST "+opsDaysPath+"/{action}", o.dayAction)
	route("POST "+opsDaysPath+"/close", o.closeNow)
	route("GET /ops/money", o.view("Money", "/ops/money", o.money))
	route("GET /ops/exceptions", o.view("Exceptions", "/ops/exceptions", o.exceptions))
	route("POST /ops/exceptions/resolve", o.resolveException)
	route("GET /ops/timeline", o.view("Timeline", "/ops/timeline", o.timeline))
	route("GET /ops/timeline/{lifecycle}", o.paymentPage)
	return nil
}

// basicAuth returns the gate for the ops routes. Both sides are hashed before the constant-time compare, so neither the
// content nor the length of the credentials shows in the time a refusal takes.
func basicAuth(cred string) (func(http.HandlerFunc) http.HandlerFunc, error) {
	if cred == "" {
		return func(h http.HandlerFunc) http.HandlerFunc { return h }, nil
	}
	user, pass, ok := strings.Cut(cred, ":")
	if !ok || user == "" || pass == "" {
		return nil, errors.New("web: the ops auth must be user:password, both parts set")
	}
	want := sha256.Sum256([]byte(user + "\x00" + pass))
	return func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			u, p, _ := r.BasicAuth()
			got := sha256.Sum256([]byte(u + "\x00" + p))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="Drizzle ops", charset="UTF-8"`)
				http.Error(w, "The ops pages need the operator's user name and password.", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}, nil
}

// view serves one read-only ops page. A failed call is a notice in the page.
func (o *opsServer) view(title, path string, build func(ctx context.Context, q url.Values) (templ.Component, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), callBudget)
		defer cancel()
		body, err := build(ctx, r.URL.Query())
		if err != nil {
			slog.Warn("dashboard: ops page failed", "path", r.URL.Path, "err", err)
			body = notice(serviceTrouble(err))
		}
		render(w, r, opsShell(title, path, body))
	}
}

// serviceError names the service a gRPC error came from, so the notice can say which one.
type serviceError struct {
	service string
	err     error
}

func (e serviceError) Error() string { return e.service + ": " + e.err.Error() }
func (e serviceError) Unwrap() error { return e.err }

func from(service string, err error) error {
	if err == nil {
		return nil
	}
	return serviceError{service, err}
}

// serviceTrouble is a failed call as the operator reads it. A refusal shows the service's own message (pour's and
// recon's say what state blocked the action); templ escapes it.
func serviceTrouble(err error) string {
	if errors.Is(err, errStale) {
		return "This day changed since the page was drawn, so nothing was sent. Look at the day again and choose again."
	}
	svc, cause := "a service", err
	var se serviceError
	if errors.As(err, &se) {
		svc, cause = se.service, se.err
	}
	st := status.Convert(cause)
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return svc + " is not reachable. Try again in a moment: a click takes effect once."
	case codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition, codes.AlreadyExists:
		return svc + " refused: " + st.Message()
	}
	return svc + " failed. Try again in a moment."
}

// dayRow is one business date on the days page, with the ways out its state allows.
type dayRow struct {
	Date, Status, Reason, Net, Intent, Hash, HashLink, At string
	Resume, Retry, ResolveUnverified                      bool
}

func (o *opsServer) days(ctx context.Context, _ url.Values) (templ.Component, error) {
	today := o.now().UTC()
	// Each close moves network-sim's business date one day on, so a second close in a day is dated after today: the
	// range runs as far ahead as pour allows, and the page keeps the newest dates.
	first := today.AddDate(0, 0, 1-opsDaysShown)
	res, err := o.Pour.ListBatches(ctx, &pourv1.ListBatchesRequest{
		From: first.Format(time.DateOnly), To: first.AddDate(0, 0, opsDaysRange).Format(time.DateOnly),
	})
	if err != nil {
		return nil, from("pour", err)
	}
	batches := res.GetBatches()
	batches = batches[:min(len(batches), opsDaysShown)]
	rows := make([]dayRow, 0, len(batches))
	for _, b := range batches {
		blocked, reason := b.GetStatus() == "blocked", b.GetBlockReason()
		row := dayRow{
			Date: b.GetBusinessDate(), Status: b.GetStatus(), Reason: reason, Net: FormatMoney(b.GetNetMinor(), "USD"),
			Intent: b.GetTransferIntentKey(), Hash: b.GetTxHash(), At: strconv.FormatInt(b.GetUpdatedAt().AsTime().UnixMicro(), 10),
			Resume:            blocked && reason != "bad_file",
			Retry:             blocked && (reason == "transfer_failed" || reason == "transfer_cancelled"),
			ResolveUnverified: blocked && reason == "transfer_unverified",
		}
		row.HashLink = o.txLink(row.Hash)
		rows = append(rows, row)
	}
	// The Close the day now button's nominal time is minted here, so a double click or a resubmit closes once.
	return daysBody(rows, opsDaysShown, today.Truncate(time.Second).Format(time.RFC3339), o.closeSchedule(ctx)), nil
}

// closeSchedule says whether pour's daily close is scheduled. A failed read is said, never fails the page.
func (o *opsServer) closeSchedule(ctx context.Context) string {
	s, err := o.Pour.GetCloseSchedule(ctx, &pourv1.GetCloseScheduleRequest{})
	switch {
	case err != nil:
		slog.Warn("dashboard: read the close schedule", "err", err)
		return "Pour did not say whether a daily close is scheduled."
	case !s.GetScheduled():
		return "No daily close is scheduled: a day closes when someone closes it."
	case s.GetPaused():
		return "A daily close is scheduled but paused."
	case s.GetNextCloseTime() == nil:
		return "A daily close is scheduled."
	}
	return "A daily close is scheduled, next at " + s.GetNextCloseTime().AsTime().UTC().Format("2006-01-02 15:04") + " UTC."
}

// closeNowAction is the days page's Close the day now; its confirm step reuses the day actions' form.
var closeNowAction = dayAction{Label: "Close the day now",
	Explain: "Pour cuts the open business day at the network now and starts its close, as the daily schedule does. A second click closes once."}

// closeNow runs Close the day now. Without confirm=yes it only draws the confirm step. Confirmed, it sends pour the
// nominal time the page minted, under the key ops:close:<nominal time>: pour closes once per nominal time, and Once
// makes a double click or concurrent clicks one call that all see the same outcome.
func (o *opsServer) closeNow(w http.ResponseWriter, r *http.Request) {
	at := r.PostFormValue("at")
	nominal, err := time.Parse(time.RFC3339, at)
	if err != nil {
		http.Error(w, "This form is not one the ops pages send. Go back to the days and try again.", http.StatusBadRequest)
		return
	}
	f := confirmForm{Action: "close", At: at, dayAction: closeNowAction}
	if r.PostFormValue("confirm") != "yes" {
		render(w, r, opsShell("Confirm", opsDaysPath, confirmStep(f)))
		return
	}
	key := "ops:close:" + nominal.UTC().Format(time.RFC3339)
	slog.Info("dashboard: ops click", "key", key)
	msg, err := o.once.Do(key, func() (string, error) {
		// Not the request's context: once sent, a click finishes even if the browser leaves, and others may wait on it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), callBudget)
		defer cancel()
		res, err := o.Pour.CloseNow(ctx, &pourv1.CloseNowRequest{NominalTime: timestamppb.New(nominal)})
		slog.Info("dashboard: ops action", "key", key, "err", err)
		if err != nil {
			return "", from("pour", err)
		}
		return "Closing " + res.GetBusinessDate() + " as " + res.GetWorkflowId() + ". The days page shows how the close goes.", nil
	})
	if err != nil {
		render(w, r, opsShell(f.Label, opsDaysPath, outcomePanel("", serviceTrouble(err), opsDaysPath)))
		return
	}
	render(w, r, opsShell(f.Label, opsDaysPath, outcomePanel(msg, "", opsDaysPath)))
}

// txLink is the explorer link of a transaction hash, or "" when no explorer is set or hash is not 32 bytes of hex.
func (o *opsServer) txLink(hash string) string {
	if o.explorer == "" || !txHash.MatchString(hash) {
		return ""
	}
	return o.explorer + "/tx/" + hash
}

// dayAction is what a button on the days page does.
type dayAction struct {
	Label, Explain string
	NeedsNote      bool
	run            func(ctx context.Context, p ops.Pour, b *pourv1.Batch, note string) (string, error)
}

var dayActions = map[string]dayAction{
	"resume": {Label: "Resume", Explain: "Pour re-checks the blocked step and goes on when it passes. It never forces a payment.",
		run: func(ctx context.Context, p ops.Pour, b *pourv1.Batch, _ string) (string, error) {
			res, err := p.ResumeDay(ctx, &pourv1.ResumeDayRequest{BusinessDate: b.GetBusinessDate()})
			if err != nil {
				return "", err
			}
			return "Resume sent for " + b.GetBusinessDate() + ". " + dayState(res.GetBatch()), nil
		}},
	"retry": {Label: "Retry settlement", NeedsNote: true,
		Explain: "Pour sends the day's settlement again as a new transfer, the same amount to the same address. Only after a failed or cancelled transfer.",
		run: func(ctx context.Context, p ops.Pour, b *pourv1.Batch, note string) (string, error) {
			_, n, ok := settlementkey.Parse(b.GetTransferIntentKey())
			if !ok {
				return "", status.Error(codes.FailedPrecondition, "the day has no settlement transfer to retry")
			}
			// The key is the next retry after the intent the page showed, so pour applies it once.
			res, err := p.RetrySettlement(ctx, &pourv1.RetrySettlementRequest{
				BusinessDate: b.GetBusinessDate(), Note: note, IdempotencyKey: settlementkey.RetryKey(b.GetBusinessDate(), n+1),
			})
			if err != nil {
				return "", err
			}
			return "Retry sent for " + b.GetBusinessDate() + " as " + res.GetBatch().GetTransferIntentKey() + ". " + dayState(res.GetBatch()), nil
		}},
	"resolve-unverified": {Label: "Resolve unverified", NeedsNote: true,
		Explain: "Treasury re-checks the transfer. If it never confirmed, treasury cancels it by its nonce, and the day can then be retried.",
		run: func(ctx context.Context, p ops.Pour, b *pourv1.Batch, note string) (string, error) {
			res, err := p.ResolveUnverified(ctx, &pourv1.ResolveUnverifiedRequest{
				BusinessDate: b.GetBusinessDate(), Note: note, IdempotencyKey: settlementkey.ResolveUnverifiedKey(b.GetBusinessDate(), note),
			})
			if err != nil {
				return "", err
			}
			return "Treasury reports the transfer " + res.GetTransferStatus() + ". " + dayState(res.GetBatch()), nil
		}},
}

func dayState(b *pourv1.Batch) string {
	if b.GetBlockReason() != "" {
		return "The day is " + b.GetStatus() + " (" + b.GetBlockReason() + ")."
	}
	return "The day is " + b.GetStatus() + "."
}

// confirmForm is the in-page confirm step of a day action: the same fields again, with confirm=yes.
type confirmForm struct {
	Action, Date, At, Note, Error string
	dayAction
}

// dayAction runs a day button. Without confirm=yes it only draws the confirm step. Confirmed, it runs under the key
// ops:<action>:<date>:<updated_at the page showed>: a double click or concurrent clicks run once and see the same
// outcome, and a click on a day that has changed since is refused before pour is called.
func (o *opsServer) dayAction(w http.ResponseWriter, r *http.Request) {
	a, ok := dayActions[r.PathValue("action")]
	date, at := r.PostFormValue("date"), r.PostFormValue("at")
	_, dateErr := time.Parse(time.DateOnly, date)
	micros, atErr := strconv.ParseInt(at, 10, 64)
	if !ok || dateErr != nil || atErr != nil {
		http.Error(w, "This form is not one the ops pages send. Go back to the days and try again.", http.StatusBadRequest)
		return
	}
	f := confirmForm{Action: r.PathValue("action"), Date: date, At: at, Note: strings.TrimSpace(r.PostFormValue("note")), dayAction: a}
	if r.PostFormValue("confirm") != "yes" {
		render(w, r, opsShell("Confirm", opsDaysPath, confirmStep(f)))
		return
	}
	switch {
	case a.NeedsNote && f.Note == "":
		f.Error = "Say why in the note. It is logged with the action."
	case utf8.RuneCountInString(f.Note) > noteMax:
		f.Error = "Keep the note to " + strconv.Itoa(noteMax) + " characters."
	}
	if f.Error != "" {
		render(w, r, opsShell("Confirm", opsDaysPath, confirmStep(f)))
		return
	}
	key := ops.Key(f.Action, date, time.UnixMicro(micros))
	// Logged before Do: a click that gets an earlier click's outcome from memory still has its note on record.
	slog.Info("dashboard: ops click", "key", key, "note", f.Note)
	msg, err := o.once.Do(key, func() (string, error) {
		// Not the request's context: once sent, a click finishes even if the browser leaves, and others may wait on it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), callBudget)
		defer cancel()
		res, err := o.Pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
		if err != nil {
			return "", from("pour", err)
		}
		if ops.Key(f.Action, date, res.GetBatch().GetUpdatedAt().AsTime()) != key {
			return "", errStale
		}
		out, err := a.run(ctx, o.Pour, res.GetBatch(), f.Note)
		slog.Info("dashboard: ops action", "key", key, "err", err)
		return out, from("pour", err)
	})
	if err != nil {
		render(w, r, opsShell(a.Label, opsDaysPath, outcomePanel("", serviceTrouble(err), opsDaysPath)))
		return
	}
	render(w, r, opsShell(a.Label, opsDaysPath, outcomePanel(msg, "", opsDaysPath)))
}

// accountRow is one line of the trial balance.
type accountRow struct {
	Code                    string
	Posted, Held, Available string
}

type agingRow struct {
	Label string
	Count int
	Held  string
}

type agingBound struct {
	label string
	upTo  time.Duration
}

// agingBounds are the hold aging buckets, youngest first; the last takes every older hold.
var agingBounds = []agingBound{{"Under 1 hour", time.Hour}, {"1 to 24 hours", 24 * time.Hour}, {"1 to 7 days", 7 * 24 * time.Hour}, {"Over 7 days", math.MaxInt64}}

type moneyPage struct {
	Debits, Credits string
	Balanced        bool
	Accounts        []accountRow
	Aging           []agingRow
	HoldsCut        bool
}

// money reads the trial balance and ages the active holds. Customer accounts are summed into one line: there is one
// per customer and agent.
//
// shortcut: the trial-balance totals, the customer sum and the hold-aging sums are shown as USD, the only currency in v1;
// split them by currency when a second one arrives.
func (o *opsServer) money(ctx context.Context, _ url.Values) (templ.Component, error) {
	tb, err := o.Ledger.TrialBalance(ctx, &ledgerv1.TrialBalanceRequest{})
	if err != nil {
		return nil, from("ledger", err)
	}
	p := moneyPage{Debits: FormatMoney(tb.GetDebitNormalMinor(), "USD"), Credits: FormatMoney(tb.GetCreditNormalMinor(), "USD"), Balanced: tb.GetBalanced()}
	var customers int
	var cPosted, cHeld, cAvailable int64
	for _, b := range tb.GetAccounts() {
		if strings.HasPrefix(b.GetAccountCode(), "customer:") {
			customers++
			cPosted, cHeld, cAvailable = cPosted+b.GetPostedMinor(), cHeld+b.GetHeldMinor(), cAvailable+b.GetAvailableMinor()
			continue
		}
		p.Accounts = append(p.Accounts, accountRow{Code: b.GetAccountCode(), Posted: FormatMoney(b.GetPostedMinor(), b.GetCurrency()),
			Held: FormatMoney(b.GetHeldMinor(), b.GetCurrency()), Available: FormatMoney(b.GetAvailableMinor(), b.GetCurrency())})
	}
	slices.SortFunc(p.Accounts, func(a, b accountRow) int { return cmp.Compare(a.Code, b.Code) })
	if customers > 0 {
		p.Accounts = append(p.Accounts, accountRow{Code: fmt.Sprintf("customer:* (%d accounts)", customers),
			Posted: FormatMoney(cPosted, "USD"), Held: FormatMoney(cHeld, "USD"), Available: FormatMoney(cAvailable, "USD")})
	}

	counts, held := make([]int, len(agingBounds)), make([]int64, len(agingBounds))
	now, token := o.now(), ""
	for range holdPages {
		res, err := o.Ledger.ListHolds(ctx, &ledgerv1.ListHoldsRequest{Limit: holdPageSize, PageToken: token, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE})
		if err != nil {
			return nil, from("ledger", err)
		}
		for _, h := range res.GetHolds() {
			age := now.Sub(h.GetCreatedAt().AsTime())
			i := slices.IndexFunc(agingBounds, func(b agingBound) bool { return age < b.upTo })
			counts[i]++
			held[i] += h.GetHeldMinor()
		}
		if token = res.GetNextPageToken(); token == "" {
			break
		}
	}
	p.HoldsCut = token != ""
	for i, b := range agingBounds {
		p.Aging = append(p.Aging, agingRow{Label: b.label, Count: counts[i], Held: FormatMoney(held[i], "USD")})
	}
	return moneyBody(p), nil
}

// stage is one step of a card payment's life and whether it has been reached.
type stage struct {
	Name string
	Done bool
}

// timelineRow is one card payment: its hold, the stage it has reached and all five stages.
type timelineRow struct {
	Lifecycle, Href, Account, Stage, Authorized, Captured, Started, Changed string
	Stages                                                                  []stage
}

// timeline lists the newest card payments from the ledger's holds, newest first, each with five stages: authorized
// and captured from the hold, cleared from pour's posted clearing record, settled from the record's day batch, and
// reconciled from recon's run for that day with no open exception naming the payment. Each comes from the service
// that owns it, whatever the hold's status: a split shipment clears while its hold is still active, and a late
// clearing posts against an expired hold. A payment that has not cleared shows the later stages as pending.
func (o *opsServer) timeline(ctx context.Context, _ url.Values) (templ.Component, error) {
	res, err := o.Ledger.ListHolds(ctx, &ledgerv1.ListHoldsRequest{Limit: timelineShown, NewestFirst: true})
	if err != nil {
		return nil, from("ledger", err)
	}
	now := o.now().UTC() // the ops pages say Times in UTC
	days := dayStages{o: o, batches: map[string]*pourv1.Batch{}, runs: map[string]bool{}}
	rows := make([]timelineRow, 0, len(res.GetHolds()))
	for _, h := range res.GetHolds() {
		stages, err := days.stages(ctx, h)
		if err != nil {
			return nil, err
		}
		rows = append(rows, timelineRow{
			Lifecycle: h.GetLifecycleId(), Href: "/ops/timeline/" + url.PathEscape(h.GetLifecycleId()), Account: h.GetAccountId(), Stage: stageName(h.GetStatus(), stages),
			Authorized: FormatMoney(h.GetAuthorizedMinor(), "USD"), Captured: FormatMoney(h.GetCapturedMinor(), "USD"),
			Started: when(h.GetCreatedAt().AsTime(), now), Changed: when(h.GetUpdatedAt().AsTime(), now), Stages: stages,
		})
	}
	return timelineBody(rows, timelineShown), nil
}

// dayStages reads the later stages of payments, keeping what a business date says so a page asks pour and recon once
// per date, not once per payment.
type dayStages struct {
	o       *opsServer
	batches map[string]*pourv1.Batch // pour's batch by business date; nil when pour has none
	runs    map[string]bool          // has a recon run, by business date
}

func (d dayStages) stages(ctx context.Context, h *ledgerv1.Hold) ([]stage, error) {
	captured := h.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED
	out := []stage{{"Authorized", true}, {"Captured", captured}, {"Cleared", false}, {"Settled", false}, {"Reconciled", false}}
	recs, err := d.o.Pour.ListClearingRecords(ctx, &pourv1.ListClearingRecordsRequest{LifecycleId: h.GetLifecycleId()})
	if err != nil {
		return nil, from("pour", err)
	}
	date := ""
	for _, r := range recs.GetRecords() {
		if r.GetStatus() == "posted" {
			date = r.GetBusinessDate() // the first day the payment cleared
			break
		}
	}
	if date == "" {
		return out, nil
	}
	out[2].Done = true
	if out[3].Done, err = d.settled(ctx, date); err != nil {
		return nil, err
	}
	if out[4].Done, err = d.reconciled(ctx, date, h.GetLifecycleId()); err != nil {
		return nil, err
	}
	return out, nil
}

func (d dayStages) batch(ctx context.Context, date string) (*pourv1.Batch, error) {
	if b, ok := d.batches[date]; ok {
		return b, nil
	}
	res, err := d.o.Pour.GetBatch(ctx, &pourv1.GetBatchRequest{BusinessDate: date})
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, from("pour", err)
	}
	d.batches[date] = res.GetBatch()
	return d.batches[date], nil
}

func (d dayStages) settled(ctx context.Context, date string) (bool, error) {
	b, err := d.batch(ctx, date)
	return b.GetStatus() == "settled", err
}

func (d dayStages) reconciled(ctx context.Context, date, lifecycle string) (bool, error) {
	ran, ok := d.runs[date]
	if !ok {
		_, err := d.o.Recon.GetRun(ctx, &reconv1.GetRunRequest{BusinessDate: date})
		if err != nil && status.Code(err) != codes.NotFound {
			return false, from("recon", err)
		}
		ran = err == nil
		d.runs[date] = ran
	}
	if !ran {
		return false, nil
	}
	open, err := d.o.Recon.ListExceptions(ctx, &reconv1.ListExceptionsRequest{BusinessDate: date, Status: "open", LifecycleId: lifecycle})
	if err != nil {
		return false, from("recon", err)
	}
	return len(open.GetExceptions()) == 0, nil
}

// stageName is the payment's state in one word: the last stage it reached, or the end of its hold when it was
// reversed or expired and nothing cleared.
func stageName(s ledgerv1.HoldStatus, stages []stage) string {
	last := ""
	for _, st := range stages {
		if st.Done {
			last = st.Name
		}
	}
	if last == "Authorized" {
		switch s {
		case ledgerv1.HoldStatus_HOLD_STATUS_REVERSED:
			return "Reversed"
		case ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED:
			return "Expired"
		}
	}
	return last
}

type exceptionRow struct {
	ID, Date, Type, Ref, Detail, Status, Note, Opened string
}

type exceptionsPage struct {
	Filter string
	Rows   []exceptionRow
}

func (o *opsServer) exceptions(ctx context.Context, q url.Values) (templ.Component, error) {
	filter := oneOf(q, "status", "open", "resolved", "all")
	req := &reconv1.ListExceptionsRequest{Status: filter}
	if filter == "all" {
		req.Status = ""
	}
	res, err := o.Recon.ListExceptions(ctx, req)
	if err != nil {
		return nil, from("recon", err)
	}
	p := exceptionsPage{Filter: filter}
	now := o.now().UTC()
	for _, e := range res.GetExceptions() {
		p.Rows = append(p.Rows, exceptionRow{ID: e.GetId(), Date: e.GetBusinessDate(), Type: e.GetType(), Ref: e.GetRef(),
			Detail: e.GetDetail(), Status: e.GetStatus(), Note: e.GetNote(), Opened: when(e.GetOpenedAt().AsTime(), now)})
	}
	return exceptionsBody(p), nil
}

// resolveException closes an exception with the operator's note under "resolve:<id>:<hex sha256 of note>", the key
// drizzlectl uses too: the same note again replays recon's stored resolution.
func (o *opsServer) resolveException(w http.ResponseWriter, r *http.Request) {
	id, note := r.PostFormValue("id"), strings.TrimSpace(r.PostFormValue("note"))
	if id == "" || note == "" || utf8.RuneCountInString(note) > noteMax {
		w.WriteHeader(http.StatusBadRequest)
		render(w, r, opsShell("Exceptions", "/ops/exceptions", outcomePanel("", "Say what was done in the note, in at most "+strconv.Itoa(noteMax)+" characters. Nothing was resolved.", "/ops/exceptions")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	res, err := o.Recon.ResolveException(ctx, &reconv1.ResolveExceptionRequest{Id: id, Note: note, IdempotencyKey: settlementkey.ResolveExceptionKey(id, note)})
	if err != nil {
		slog.Warn("dashboard: resolve exception failed", "id", id, "err", err)
		render(w, r, opsShell("Exceptions", "/ops/exceptions", outcomePanel("", serviceTrouble(from("recon", err)), "/ops/exceptions")))
		return
	}
	render(w, r, opsShell("Exceptions", "/ops/exceptions", outcomePanel("Exception "+res.GetException().GetId()+" is "+res.GetException().GetStatus()+".", "", "/ops/exceptions")))
}
