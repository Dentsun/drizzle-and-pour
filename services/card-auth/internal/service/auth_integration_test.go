//go:build integration

package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/cardauthtest"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/config"
)

func TestAuth_Approved(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

	reply := e.send(c, p.msg())

	if mti(reply) != "0110" || code(reply) != "00" {
		t.Fatalf("reply %s code %s, want 0110 00", mti(reply), code(reply))
	}
	approval, _ := reply.GetString(38)
	if !regexp.MustCompile(`^[A-Z0-9]{6}$`).MatchString(approval) {
		t.Fatalf("DE38 = %q, want 6 characters of [A-Z0-9]", approval)
	}
	holds := e.ledger.PlaceHolds()
	if len(holds) != 1 || holds[0].GetIdempotencyKey() != "hold:"+lc(1) || holds[0].GetAmount().GetAmountMinor() != 450 ||
		holds[0].GetAmount().GetCurrency() != "USD" || holds[0].GetAccountId() != "ledger-1" || holds[0].GetLifecycleId() != lc(1) {
		t.Fatalf("PlaceHold calls: %v", holds)
	}
	if life := time.Until(holds[0].GetExpiresAt().AsTime()); life < 6*24*time.Hour || life > 8*24*time.Hour {
		t.Fatalf("hold expires in %v, want about 7 days", life)
	}
	row := e.row(p.key())
	if row.Status != statusDone || row.Kind != kindAuth || deref(row.ResponseCode) != "00" || deref(row.ApprovalCode) != approval || row.AmountMinor != 450 || deref(row.HoldID) == "" {
		t.Fatalf("row: %+v", row)
	}
	events := e.outbox("card.authorized")
	if len(events) != 1 || events[0].AggregateType != "auth" || events[0].AggregateID != "acct-1" || events[0].Traceparent == nil || *events[0].Traceparent == "" {
		t.Fatalf("card.authorized events: %+v", events)
	}
	var ev eventsv1.CardAuthorized
	events[0].into(t, &ev)
	if ev.GetLifecycleId() != lc(1) || ev.GetStan() != stanOf(1) || ev.GetAmountMinor() != 450 || ev.GetCurrency() != "USD" || ev.GetMcc() != "5814" ||
		ev.GetMerchantId() != "MERCHANT0000001" || ev.GetApprovalCode() != approval || ev.GetHoldId() != deref(row.HoldID) || ev.GetLedgerAccountId() != "ledger-1" {
		t.Fatalf("event: %v", &ev)
	}
	req := e.policy.AuthorizeRequests()[0]
	if req.GetStan() != stanOf(1) || req.GetLifecycleId() != lc(1) || req.GetMcc() != "5814" || req.GetExpiry() != "2912" || req.GetMerchantId() != "MERCHANT0000001" || len(req.GetPanHmac()) != 32 {
		t.Fatalf("policy request: %v", req)
	}
	// What the hands-on check shows: psql on the card_auth database prints these rows.
	t.Logf("0110 DE39=%s DE38=%s", code(reply), approval)
	t.Logf("psql: select dedupe_key, kind, status, response_code, approval_code, hold_id, amount_minor from auth_messages -> %s | %s | %s | %s | %s | %s | %d",
		row.DedupeKey, row.Kind, row.Status, deref(row.ResponseCode), deref(row.ApprovalCode), deref(row.HoldID), row.AmountMinor)
	t.Logf("psql: select event_type, aggregate_id, traceparent from outbox -> %s %s %s", events[0].EventType, events[0].AggregateID, *events[0].Traceparent)
}

func TestAuth_DeclineCodes(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	type want struct{ code, aggregate string }
	wants := map[string]want{}
	n := 0
	next := func() tap {
		n++
		return tap{lifecycle: lc(n), stan: stanOf(n), amount: 500}
	}

	for _, tc := range []struct {
		reason commonv1.Reason
		code   string
	}{
		{commonv1.Reason_REASON_CARD_NOT_FOUND, "14"}, {commonv1.Reason_REASON_CARD_INACTIVE, "62"}, {commonv1.Reason_REASON_CARD_EXPIRED, "54"},
		{commonv1.Reason_REASON_SPENDER_EXPIRED, "54"}, {commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, "12"}, {commonv1.Reason_REASON_MCC_BLOCKED, "57"},
		{commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED, "57"}, {commonv1.Reason_REASON_LIMIT_EXCEEDED, "61"}, {commonv1.Reason_REASON_LIFECYCLE_REVERSED, "05"},
		{commonv1.Reason_REASON_UNBALANCED, "96"},
	} {
		reason := tc.reason
		e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
			resp := &policyv1.AuthorizeResponse{Reason: reason}
			if reason != commonv1.Reason_REASON_CARD_NOT_FOUND { // an unknown card has no account
				resp.AccountId, resp.LedgerAccountId = "acct-1", "ledger-1"
			}
			return resp, nil
		})
		p := next()
		reply := e.send(c, p.msg())
		if mti(reply) != "0110" || code(reply) != tc.code || reply.GetField(38) != nil {
			t.Errorf("%v: reply %s code %s with DE38 %v, want %s without one", reason, mti(reply), code(reply), reply.GetField(38) != nil, tc.code)
		}
		agg := "acct-1"
		if reason == commonv1.Reason_REASON_CARD_NOT_FOUND {
			agg = p.lifecycle
		}
		wants[p.lifecycle] = want{tc.code, agg}
	}

	// Declines that need no policy.
	before := len(e.policy.AuthorizeRequests())
	p := next()
	p.procCode = "200000"
	if r := e.send(c, p.msg()); code(r) != "12" {
		t.Errorf("processing code 200000: code %s, want 12", code(r))
	}
	wants[p.lifecycle] = want{"12", p.lifecycle}
	p = next()
	p.amount = 0
	if r := e.send(c, p.msg()); code(r) != "13" {
		t.Errorf("zero amount: code %s, want 13", code(r))
	}
	wants[p.lifecycle] = want{"13", p.lifecycle}
	if got := len(e.policy.AuthorizeRequests()); got != before {
		t.Errorf("policy was called %d times for declines that need no policy", got-before)
	}

	// A currency other than 840 goes to policy as the raw code; policy declines it.
	e.policy.SetAuthorize(func(r *policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		if r.GetAmount().GetCurrency() != "USD" {
			return &policyv1.AuthorizeResponse{Reason: commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, AccountId: "acct-1", LedgerAccountId: "ledger-1"}, nil
		}
		return &policyv1.AuthorizeResponse{Approved: true}, nil
	})
	p = next()
	p.currency = "978"
	if r := e.send(c, p.msg()); code(r) != "12" {
		t.Errorf("EUR: code %s, want 12", code(r))
	}
	wants[p.lifecycle] = want{"12", "acct-1"}
	if got := e.policy.AuthorizeRequests(); got[len(got)-1].GetAmount().GetCurrency() != "978" {
		t.Errorf("policy saw currency %q, want 978", got[len(got)-1].GetAmount().GetCurrency())
	}

	// Policy calling the request invalid is a 96, not a timeout.
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "bad")
	})
	p = next()
	if r := e.send(c, p.msg()); code(r) != "96" {
		t.Errorf("policy InvalidArgument: code %s, want 96", code(r))
	}
	wants[p.lifecycle] = want{"96", p.lifecycle}

	if holds := e.ledger.PlaceHolds(); len(holds) != 0 {
		t.Errorf("a decline placed %d holds", len(holds))
	}
	if got := e.outbox("card.authorized"); len(got) != 0 {
		t.Errorf("%d card.authorized events after only declines", len(got))
	}
	declined := e.outbox("card.declined")
	if len(declined) != len(wants) {
		t.Fatalf("%d card.declined events, want %d", len(declined), len(wants))
	}
	for _, row := range declined {
		var ev eventsv1.CardDeclined
		row.into(t, &ev)
		w, ok := wants[ev.GetLifecycleId()]
		if !ok || ev.GetResponseCode() != w.code || row.AggregateID != w.aggregate {
			t.Errorf("event for %s: code %s keyed %s, want %+v", ev.GetLifecycleId(), ev.GetResponseCode(), row.AggregateID, w)
		}
	}
}

func TestAuth_DuplicateRequest_SameReply(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

	var approvals []string
	for range 3 {
		reply := e.send(c, p.msg())
		if code(reply) != "00" {
			t.Fatalf("code %s, want 00", code(reply))
		}
		a, _ := reply.GetString(38)
		approvals = append(approvals, a)
	}
	if approvals[0] != approvals[1] || approvals[1] != approvals[2] || approvals[0] == "" {
		t.Fatalf("approval codes differ: %v", approvals)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls for three identical requests, want 1", got)
	}
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls, want 1", got)
	}
	if got := len(e.outbox("card.authorized")); got != 1 {
		t.Errorf("%d events, want 1", got)
	}
	if e.ledger.Funds() != 1_000_000-450 || e.rowCount() != 1 {
		t.Errorf("funds %d, rows %d: the hold was taken more than once", e.ledger.Funds(), e.rowCount())
	}
}

func TestAuth_LiveDuplicate_WaitsNeverAnswers91(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.policy.SetDelay(40 * time.Millisecond)
	a, b := e.client(), e.client() // one client cannot hold two identical requests in flight
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

	replies := make([]string, 2)
	approvals := make([]string, 2)
	var wg sync.WaitGroup
	for i, cl := range []*iso8583.Client{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := trySend(cl, p.msg(), 5*time.Second)
			replies[i], approvals[i] = replyCodes(r, err)
		}()
	}
	wg.Wait()

	if replies[0] != "00" || replies[1] != "00" || approvals[0] != approvals[1] || approvals[0] == "" {
		t.Fatalf("replies %v, approval codes %v: both must be 00 with the same code", replies, approvals)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls, want 1", got)
	}
}

func replyCodes(r *moov.Message, err error) (string, string) {
	if err != nil {
		return "error: " + err.Error(), ""
	}
	c, _ := r.GetString(39)
	a, _ := r.GetString(38)
	return c, a
}

func TestAuth_Concurrent_LastFunds(t *testing.T) {
	e := newEnv(t, 500, roomyOptions())
	c := e.client()
	taps := make([]tap, 20)
	for i := range taps {
		taps[i] = tap{lifecycle: lc(i + 1), stan: stanOf(i + 1), amount: 500}
	}
	got := e.sendAllTaps(c, taps)

	counts := map[string]int{}
	for _, c := range got {
		counts[c]++
	}
	if counts["00"] != 1 || counts["51"] != 19 {
		t.Fatalf("reply codes %v, want one 00 and nineteen 51", counts)
	}
	if got := len(e.policy.Releases()); got != 19 {
		t.Errorf("%d policy.Release calls, want 19", got)
	}
	if e.ledger.Funds() != 0 {
		t.Errorf("funds left %d, want 0", e.ledger.Funds())
	}
	if a, d := len(e.outbox("card.authorized")), len(e.outbox("card.declined")); a != 1 || d != 19 {
		t.Errorf("%d authorized and %d declined events, want 1 and 19", a, d)
	}
}

func (e *env) sendAllTaps(c *iso8583.Client, taps []tap) []string {
	e.t.Helper()
	out := make([]string, len(taps))
	var wg sync.WaitGroup
	for i, p := range taps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := trySend(c, p.msg(), 10*time.Second)
			out[i], _ = replyCodes(r, err)
		}()
	}
	wg.Wait()
	return out
}

func TestAuth_LedgerRefuses_ReleasesReservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason commonv1.Reason
		want   string
	}{
		{"no funds", commonv1.Reason_REASON_INSUFFICIENT_FUNDS, "51"},
		{"hold not active", commonv1.Reason_REASON_HOLD_NOT_ACTIVE, "05"},
		{"hold not found", commonv1.Reason_REASON_HOLD_NOT_FOUND, "05"},
		{"lifecycle reversed", commonv1.Reason_REASON_LIFECYCLE_REVERSED, "05"},
		{"anything else", commonv1.Reason_REASON_INVALID_POSTING, "96"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, 1_000_000, roomyOptions())
			e.ledger.Fail("PlaceHold", cardauthtest.Refusal(codes.FailedPrecondition, tc.reason))
			p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

			reply := e.send(e.client(), p.msg())

			if code(reply) != tc.want {
				t.Fatalf("code %s, want %s", code(reply), tc.want)
			}
			if rel := e.policy.Releases(); len(rel) != 1 || rel[0] != (cardauthtest.Release{Lifecycle: lc(1), Stan: stanOf(1)}) {
				t.Errorf("policy releases: %v, want one for the reservation", rel)
			}
			if row := e.row(p.key()); row.Status != statusDone || deref(row.ResponseCode) != tc.want {
				t.Errorf("row: %+v", row)
			}
			if got := e.outbox("card.declined"); len(got) != 1 {
				t.Errorf("%d card.declined events, want 1", len(got))
			}
		})
	}

	t.Run("a failing policy.Release goes to the void path", func(t *testing.T) {
		e := newEnv(t, 1_000_000, roomyOptions())
		e.ledger.Fail("PlaceHold", cardauthtest.Refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS))
		e.policy.FailRelease(status.Error(codes.Unavailable, "down"))
		p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

		reply := e.send(e.client(), p.msg())

		if code(reply) != "91" {
			t.Fatalf("code %s, want 91", code(reply))
		}
		if row := e.row(p.key()); row.Status != statusVoidPending {
			t.Fatalf("row status %s, want void_pending", row.Status)
		}
		e.policy.FailRelease(nil)
		if n := e.h.VoidPending(context.Background()); n != 1 {
			t.Fatalf("void loop finished %d rows, want 1", n)
		}
		if rel := e.policy.Releases(); len(rel) != 1 {
			t.Errorf("policy releases: %v, want the void loop's one", rel)
		}
	})
}

func TestAuth_MarkBudget_FromOptions_NoReplyWhenSpent(t *testing.T) {
	opts := realOptions()
	opts.MarkBudget = time.Nanosecond
	e := newEnv(t, 1_000_000, opts)
	e.policy.SetDelay(120 * time.Millisecond)
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

	if r, err := trySend(e.client(), p.msg(), 500*time.Millisecond); err == nil {
		t.Fatalf("got a reply %s: a spent mark budget must send none", code(r))
	}
	if row := e.row(p.key()); row.Status == statusVoidPending {
		t.Errorf("row is void_pending: the mark ran past its budget")
	}
}

// A Postgres stall as long as the one that blew policy's budget must not cost the tap its 91: the mark at the
// production default budget waits out a row lock that a 20 ms mark did not (the make load "no reply" taps).
func TestAuth_MarkBudget_Default_91SurvivesAStall(t *testing.T) {
	opts := realOptions()
	opts.MarkBudget = config.DefaultMarkBudget
	e := newEnv(t, 1_000_000, opts)
	e.warmMarkPool()
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	var stall sync.WaitGroup
	t.Cleanup(stall.Wait)
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		// The row lock starts with the policy call and ends about 60 ms later: past a 20 ms mark, inside the default.
		tx, err := e.db.Owner.Begin(context.Background())
		if err != nil {
			t.Error(err)
			return nil, err
		}
		if _, err := tx.Exec(context.Background(), "select 1 from auth_messages where dedupe_key = $1 for update", p.key()); err != nil {
			t.Error(err)
			_ = tx.Rollback(context.Background())
			return nil, err
		}
		stall.Add(1)
		go func() {
			defer stall.Done()
			time.Sleep(60 * time.Millisecond)
			if err := tx.Commit(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		time.Sleep(2 * e.opts.PolicyBudget)
		return nil, status.Error(codes.DeadlineExceeded, "too late")
	})

	reply, err := trySend(e.client(), p.msg(), 2*time.Second)

	if got, _ := replyCodes(reply, err); got != "91" {
		t.Fatalf("reply %s: want a 91 after the mark waited out the stall", got)
	}
	if row := e.row(p.key()); row.Status != statusVoidPending || deref(row.ResponseCode) != "91" {
		t.Fatalf("row: %+v, want void_pending with response code 91", row)
	}
	if len(e.outbox("")) != 0 {
		t.Errorf("a timed-out message published an event")
	}
	if n := e.h.VoidPending(context.Background()); n != 1 {
		t.Fatalf("void loop finished %d rows, want 1", n)
	}
	if got := len(e.ledger.Releases()); got != 1 {
		t.Errorf("%d ledger releases, want 1", got)
	}
	if got := len(e.policy.Releases()); got != 1 {
		t.Errorf("%d policy releases, want 1", got)
	}
}

// A duplicate whose first attempt is past its deadline but still inside the mark's budget keeps waiting: the owner may
// be marking the row void_pending, and a takeover would run the steps again. It then answers the owner's 91.
func TestAuth_DuplicateWaiter_OwnerStillMarking_NoTakeover(t *testing.T) {
	opts := realOptions()
	opts.Deadline, opts.PolicyBudget, opts.LedgerBudget, opts.MarkBudget = 100*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, 400*time.Millisecond
	e := newEnv(t, 1_000_000, opts)
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	// 50 ms past the deadline: stale if the grace were a fixed 20 ms, alive while the mark may still take 400 ms.
	e.insertRow(p.key(), kindAuth, lc(1), stanOf(1), statusInFlight, 450, time.Now().Add(-150*time.Millisecond))
	var owner sync.WaitGroup
	t.Cleanup(owner.Wait)
	owner.Add(1)
	go func() {
		defer owner.Done()
		time.Sleep(100 * time.Millisecond)
		_, err := e.db.Owner.Exec(context.Background(), "update auth_messages set status = 'void_pending', response_code = '91' where dedupe_key = $1", p.key())
		if err != nil {
			t.Error(err)
		}
	}()

	reply, err := trySend(e.client(), p.msg(), 3*time.Second)

	if got, _ := replyCodes(reply, err); got != "91" {
		t.Fatalf("reply %s: want the owner's 91", got)
	}
	if got := len(e.policy.AuthorizeRequests()); got != 0 {
		t.Errorf("%d policy calls: the waiter took over a row whose owner was still marking", got)
	}
}

// A row nobody finishes is taken over once the deadline plus the mark budget has passed, and the waiter's cap leaves it
// time to get there: it does not wait forever, and it does not give up before the takeover point.
func TestAuth_DuplicateWaiter_DeadOwner_TakesOverAtDeadlinePlusMarkBudget(t *testing.T) {
	opts := realOptions()
	opts.Deadline, opts.PolicyBudget, opts.LedgerBudget, opts.MarkBudget = 100*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, 300*time.Millisecond
	e := newEnv(t, 1_000_000, opts)
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	e.insertRow(p.key(), kindAuth, lc(1), stanOf(1), statusInFlight, 450, time.Now())
	start := time.Now()

	reply, err := trySend(e.client(), p.msg(), 3*time.Second)

	if got, _ := replyCodes(reply, err); got != "00" {
		t.Fatalf("reply %s: want the takeover's 00", got)
	}
	if took := time.Since(start); took < opts.Deadline+opts.MarkBudget-50*time.Millisecond {
		t.Errorf("took over after %v, before the deadline plus the mark budget", took)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls, want 1", got)
	}
}

func TestAuth_Deadline_Replies91_ThenVoids(t *testing.T) {
	e := newEnv(t, 1_000_000, realOptions())
	e.policy.SetDelay(120 * time.Millisecond)
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	start := time.Now()

	reply := e.send(e.client(), p.msg())

	if code(reply) != "91" || mti(reply) != "0110" || reply.GetField(38) != nil {
		t.Fatalf("reply %s code %s, want 0110 91", mti(reply), code(reply))
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("the 91 took %v", took)
	}
	// The row says void_pending by the time the 91 is out: the loop has not run (its interval is an hour).
	if row := e.row(p.key()); row.Status != statusVoidPending || deref(row.ResponseCode) != "91" {
		t.Fatalf("row at the time of the reply: %+v", row)
	}
	if len(e.outbox("")) != 0 {
		t.Errorf("a timed-out message published an event")
	}
	e.policy.SetDelay(0)

	if n := e.h.VoidPending(context.Background()); n != 1 {
		t.Fatalf("void loop finished %d rows, want 1", n)
	}
	rel := e.ledger.Releases()
	if len(rel) != 1 || rel[0].GetIdempotencyKey() != "void:"+lc(1)+":"+stanOf(1) || rel[0].GetAmountMinor() != 0 || rel[0].GetIncrementKey() != "" || rel[0].GetLifecycleId() != lc(1) {
		t.Errorf("ledger releases: %v", rel)
	}
	if pr := e.policy.Releases(); len(pr) != 1 {
		t.Errorf("policy releases: %v, want one", pr)
	}
	if row := e.row(p.key()); row.Status != statusVoided {
		t.Errorf("row status %s, want voided", row.Status)
	}
	if n := e.h.VoidPending(context.Background()); n != 0 || len(e.ledger.Releases()) != 1 || len(e.policy.Releases()) != 1 {
		t.Errorf("a second pass voided %d rows and called again", n)
	}
}

func TestAuth_RetryAfter91_ReplaysStored91(t *testing.T) {
	e := newEnv(t, 1_000_000, realOptions())
	c := e.client()
	e.policy.SetDelay(120 * time.Millisecond)
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	if r := e.send(c, p.msg()); code(r) != "91" {
		t.Fatalf("first reply %s, want 91", code(r))
	}
	e.policy.SetDelay(0)

	reply := e.send(c, p.msg())

	if code(reply) != "91" {
		t.Errorf("retry code %s, want the stored 91", code(reply))
	}
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls, want 1: the retry must not run the steps again", got)
	}
	if len(e.ledger.PlaceHolds()) != 0 {
		t.Errorf("a hold was placed for a message answered 91")
	}
	// After the void it is still 91, from 'voided'.
	e.h.VoidPending(context.Background())
	if r := e.send(c, p.msg()); code(r) != "91" {
		t.Errorf("retry after the void: code %s, want 91", code(r))
	}
}

func TestAuth_LatePlaceHold_AfterReversal_Code05(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	if r := e.send(c, reversal(lc(1), stanOf(9), -1)); code(r) != "00" {
		t.Fatalf("reversal code %s, want 00", code(r))
	}
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}

	reply := e.send(c, p.msg())

	if code(reply) != "05" {
		t.Fatalf("code %s, want 05", code(reply))
	}
	if rel := e.policy.Releases(); len(rel) != 1 {
		t.Errorf("policy releases: %v, want the reservation given back", rel)
	}
	if e.ledger.Funds() != 1_000_000 {
		t.Errorf("funds %d: a hold was taken after the reversal", e.ledger.Funds())
	}
}

func TestAuth_Increment_UsesIncrementKey(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	base := tap{lifecycle: lc(1), stan: stanOf(1), amount: 1000, de48: "FIN"}
	inc := tap{lifecycle: lc(1), stan: stanOf(2), amount: 500, de48: "INC"}
	if r := e.send(c, base.msg()); code(r) != "00" {
		t.Fatalf("base code %s", code(r))
	}

	reply := e.send(c, inc.msg())

	if code(reply) != "00" {
		t.Fatalf("increment code %s, want 00", code(reply))
	}
	incs := e.ledger.Increments()
	if len(incs) != 1 || incs[0].GetIdempotencyKey() != "inc:"+lc(1)+":"+stanOf(2) || incs[0].GetAmount().GetAmountMinor() != 500 || incs[0].GetLifecycleId() != lc(1) {
		t.Fatalf("IncrementHold calls: %v", incs)
	}
	if len(e.ledger.PlaceHolds()) != 1 || e.ledger.Held(lc(1)) != 1500 {
		t.Errorf("place holds %d, held %d", len(e.ledger.PlaceHolds()), e.ledger.Held(lc(1)))
	}
	row := e.row(inc.key())
	if row.Kind != kindIncrement || row.AmountMinor != 500 || row.Status != statusDone {
		t.Errorf("increment row: %+v", row)
	}
	if reqs := e.policy.AuthorizeRequests(); len(reqs) != 2 || reqs[1].GetStan() != stanOf(2) || reqs[1].GetAmount().GetAmountMinor() != 500 {
		t.Errorf("policy requests: %v", reqs)
	}
	// A repeat of the increment adds nothing.
	if r := e.send(c, inc.msg()); code(r) != "00" || len(e.ledger.Increments()) != 1 {
		t.Errorf("repeat: code %s, %d increment calls", code(r), len(e.ledger.Increments()))
	}
}

func TestAuth_IncrementTimeout_VoidsOnlyThatIncrement(t *testing.T) {
	e := newEnv(t, 1_000_000, realOptions())
	c := e.client()
	base := tap{lifecycle: lc(1), stan: stanOf(1), amount: 1000}
	inc := tap{lifecycle: lc(1), stan: stanOf(2), amount: 500, de48: "INC"}
	if r := e.send(c, base.msg()); code(r) != "00" {
		t.Fatalf("base code %s", code(r))
	}
	e.ledger.SetDelay(150*time.Millisecond, true) // the ledger applies the increment, then answers too late

	reply := e.send(c, inc.msg())

	if code(reply) != "91" {
		t.Fatalf("increment code %s, want 91", code(reply))
	}
	e.ledger.SetDelay(0, false)
	if e.ledger.Held(lc(1)) != 1500 {
		t.Fatalf("held %d: the late increment should have landed", e.ledger.Held(lc(1)))
	}

	if n := e.h.VoidPending(context.Background()); n != 1 {
		t.Fatalf("void loop finished %d rows, want 1", n)
	}

	rel := e.ledger.Releases()
	if len(rel) != 1 || rel[0].GetIncrementKey() != "inc:"+lc(1)+":"+stanOf(2) || rel[0].GetAmountMinor() != 500 || rel[0].GetIdempotencyKey() != "void:"+lc(1)+":"+stanOf(2) {
		t.Fatalf("ledger releases: %v", rel)
	}
	if e.ledger.Held(lc(1)) != 1000 || e.ledger.HoldStatus(lc(1)) != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
		t.Errorf("held %d status %v: only the increment should be released", e.ledger.Held(lc(1)), e.ledger.HoldStatus(lc(1)))
	}
	if pr := e.policy.Releases(); len(pr) != 1 || pr[0].Stan != stanOf(2) {
		t.Errorf("policy releases: %v, want only the increment's stan", pr)
	}
	if row := e.row(base.key()); row.Status != statusDone {
		t.Errorf("base row %+v", row)
	}
}

func TestAuth_StaleInFlight_TakenOver(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	e.insertRow(p.key(), kindAuth, lc(1), stanOf(1), statusInFlight, 450, time.Now().Add(-time.Minute))

	reply := e.send(e.client(), p.msg())

	if code(reply) != "00" {
		t.Fatalf("code %s, want 00", code(reply))
	}
	if row := e.row(p.key()); row.Status != statusDone || deref(row.ApprovalCode) == "" {
		t.Errorf("row: %+v", row)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls, want 1", got)
	}
}

func TestAuth_CompletionLosesRace_AnswersStored91(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	// While policy answers, another actor marks the row void_pending: the completion then updates nothing.
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		_, err := e.db.Owner.Exec(context.Background(), "update auth_messages set status = 'void_pending', response_code = '91' where dedupe_key = $1", p.key())
		if err != nil {
			t.Error(err)
		}
		return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-1", LedgerAccountId: "ledger-1"}, nil
	})

	reply := e.send(e.client(), p.msg())

	if code(reply) != "91" || reply.GetField(38) != nil {
		t.Fatalf("code %s, want the stored 91", code(reply))
	}
	if row := e.row(p.key()); row.Status != statusVoidPending {
		t.Errorf("row status %s, want it left void_pending", row.Status)
	}
	if len(e.outbox("")) != 0 {
		t.Errorf("a completion that lost the race published an event")
	}
	if n := e.h.VoidPending(context.Background()); n != 1 || e.ledger.Funds() != 1_000_000 {
		t.Errorf("void loop finished %d rows, funds %d: the hold must be given back", n, e.ledger.Funds())
	}
}

func TestAuth_MissingField_Code30_NoRow(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	// DE11 is left out: a message without a STAN cannot be sent on a client, which matches replies by it.
	for _, de := range []int{2, 3, 4, 7, 14, 18, 32, 42, 49, 62} {
		p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450, drop: []int{de}}
		reply := e.send(c, p.msg())
		if mti(reply) != "0110" || code(reply) != "30" {
			t.Errorf("without DE%d: reply %s code %s, want 0110 30", de, mti(reply), code(reply))
		}
	}
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450, de48: "XYZ"}
	if r := e.send(c, p.msg()); code(r) != "30" {
		t.Errorf("DE48 XYZ: code %s, want 30", code(r))
	}
	if e.rowCount() != 0 || len(e.outbox("")) != 0 || len(e.policy.AuthorizeRequests()) != 0 {
		t.Errorf("a format error left a row, an event or a policy call")
	}
}

func TestAuth_Latency_Report(t *testing.T) {
	e := newEnv(t, 1_000_000_000, realOptions())
	c := e.client()
	const n = 300
	took := make([]time.Duration, 0, n)
	timeouts := 0
	for i := 1; i <= n; i++ {
		p := tap{lifecycle: lc(i), stan: stanOf(i), amount: 100}
		start := time.Now()
		reply := e.send(c, p.msg())
		took = append(took, time.Since(start))
		switch code(reply) {
		case "00":
		case "91":
			timeouts++
		default:
			t.Fatalf("tap %d: code %s", i, code(reply))
		}
	}
	// A report only: the latency gate is make load, not a timing assertion inside go test.
	t.Logf("%d sequential taps: p50 %v, p99 %v, max %v, 91s: %d", n, percentile(took, 0.50), percentile(took, 0.99), percentile(took, 1), timeouts)
}

// capturedLogs swaps the default logger for one that writes to a buffer, for the length of the test.
type capturedLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capturedLogs) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capturedLogs) String() string { c.mu.Lock(); defer c.mu.Unlock(); return c.buf.String() }

func captureLogs(t *testing.T) *capturedLogs {
	t.Helper()
	logs := &capturedLogs{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

func TestAuth_NeverExposesPAN(t *testing.T) {
	logs := captureLogs(t)
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	firstSpan := len(spans.Ended())

	e.send(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}.msg()) // approved
	e.policy.Decline(commonv1.Reason_REASON_CARD_INACTIVE)
	e.send(c, tap{lifecycle: lc(2), stan: stanOf(2), amount: 450}.msg()) // declined
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		return nil, status.Error(codes.Unavailable, "policy down")
	})
	e.send(c, tap{lifecycle: lc(3), stan: stanOf(3), amount: 450}.msg())                  // failing: 91
	e.send(c, tap{lifecycle: lc(4), stan: stanOf(4), amount: 450, drop: []int{42}}.msg()) // format error
	e.h.VoidPending(context.Background())

	secrets := []string{testPAN, hex.EncodeToString(e.policy.AuthorizeRequests()[0].GetPanHmac())}
	var seen strings.Builder
	seen.WriteString(logs.String())
	for _, s := range spans.Ended()[firstSpan:] {
		fmt.Fprintf(&seen, "%s %v %v %v", s.Name(), s.Attributes(), s.Events(), s.Status())
	}
	for _, row := range e.outbox("") {
		seen.Write(row.Payload)
	}
	for _, secret := range secrets {
		if strings.Contains(seen.String(), secret) {
			t.Errorf("logs, spans or events contain %q", secret[:6]+"...")
		}
	}
	if seen.Len() == 0 || !strings.Contains(seen.String(), "response_code") {
		t.Fatalf("nothing was captured to check")
	}
	root := spans.Ended()[firstSpan]
	attrs := map[string]string{}
	for _, kv := range root.Attributes() {
		attrs[string(kv.Key)] = kv.Value.String()
	}
	if attrs["mti"] != "0100" || attrs["stan"] != stanOf(1) || attrs["lifecycle_id"] != lc(1) || attrs["response_code"] != "00" {
		t.Errorf("root span attributes: %v", attrs)
	}
}

func TestAuth_Duplicate_And_Concurrent_SameRequest(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.policy.SetDelay(10 * time.Millisecond) // keeps the copies overlapping
	p := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	call := e.oneShot(p.msg)

	idempotencytest.Concurrent(t, 8, call)
	idempotencytest.Duplicate(t, call)

	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls for ten copies of one message, want 1", got)
	}
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls for ten copies of one message, want 1", got)
	}
	if got := len(e.outbox("card.authorized")); got != 1 || e.ledger.Funds() != 1_000_000-450 || e.rowCount() != 1 {
		t.Errorf("%d events, funds %d, %d rows: the message took effect more than once", got, e.ledger.Funds(), e.rowCount())
	}
}
