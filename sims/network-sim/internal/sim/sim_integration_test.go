//go:build integration

package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

func TestMain(m *testing.M) { os.Exit(networksimtest.Main(m)) }

const (
	testPAN   = "9999420000000012"
	acquirer  = "100001"
	coffee    = "SIMCOFFEE000001"
	otherCard = "9999420000000020"
)

type env struct {
	db     *networksimtest.DB
	issuer *networksimtest.Issuer
	sim    *sim.Sim
}

func newEnv(t *testing.T, replyTimeout time.Duration) *env {
	t.Helper()
	db := networksimtest.New(t)
	issuer := networksimtest.StartIssuer(t)
	s, err := sim.New(db.AppPool(8), clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC)), issuer.Dial(t),
		sim.Options{AcquirerID: acquirer, ReplyTimeout: replyTimeout})
	if err != nil {
		t.Fatal(err)
	}
	return &env{db: db, issuer: issuer, sim: s}
}

func (e *env) auth(t *testing.T, amount int64) sim.Outcome {
	t.Helper()
	o, err := e.sim.Authorize(context.Background(), sim.AuthRequest{PAN: testPAN, Expiry: "2912", AmountMinor: amount, MerchantID: coffee})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func field(t *testing.T, m *moov.Message, de int) string {
	t.Helper()
	if m.GetField(de) == nil {
		return ""
	}
	v, err := m.GetString(de)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mti(m *moov.Message) string { s, _ := m.GetMTI(); return s }

func TestNetworkSim_AssignsUniqueLifecycleIDs(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	const n = 40
	outs := make([]sim.Outcome, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = e.sim.Authorize(context.Background(), sim.AuthRequest{PAN: testPAN, Expiry: "2912", AmountMinor: 450, MerchantID: coffee})
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	lifecycles, stans := map[string]bool{}, map[string]bool{}
	for _, o := range outs {
		if len(o.LifecycleID) != 15 || strings.Trim(o.LifecycleID, "0123456789") != "" {
			t.Fatalf("lifecycle ID %q is not 15 digits", o.LifecycleID)
		}
		lifecycles[o.LifecycleID], stans[o.STAN] = true, true
	}
	if len(lifecycles) != n || len(stans) != n {
		t.Errorf("%d lifecycle IDs and %d STANs for %d authorizations, want all distinct", len(lifecycles), len(stans), n)
	}
}

// The sequences live in Postgres, so a new process on the same database carries on where the old one stopped.
func TestNetworkSim_RestartKeepsSequence(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	first := e.auth(t, 450)
	second := e.auth(t, 450)

	restarted, err := sim.New(e.db.AppPool(2), clock.System(), e.issuer.Dial(t), sim.Options{AcquirerID: acquirer, ReplyTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	third, err := restarted.Authorize(context.Background(), sim.AuthRequest{PAN: testPAN, Expiry: "2912", AmountMinor: 450, MerchantID: coffee})
	if err != nil {
		t.Fatal(err)
	}
	if first.LifecycleID >= second.LifecycleID || second.LifecycleID >= third.LifecycleID {
		t.Errorf("lifecycle IDs %s, %s, %s: the restarted simulator did not continue the sequence", first.LifecycleID, second.LifecycleID, third.LifecycleID)
	}
	if third.STAN == first.STAN || third.STAN == second.STAN {
		t.Errorf("STAN %s repeated after the restart", third.STAN)
	}
}

func TestAuthorize_BuildsTheProfileMessageAndStoresTheAnswer(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	o := e.auth(t, 450)
	if o.ResponseCode != "00" || o.ApprovalCode != "APPR01" || o.TimedOut {
		t.Fatalf("outcome %+v, want 00 with the issuer's approval code", o)
	}
	msgs := e.issuer.Messages()
	if len(msgs) != 1 {
		t.Fatalf("issuer got %d messages, want 1", len(msgs))
	}
	m := msgs[0]
	want := map[int]string{
		2: testPAN, 3: "000000", 4: "450", 7: "1205103015", 11: o.STAN, 14: "2912", 18: "5814", 22: "071", 32: acquirer,
		42: coffee, 43: "CORNER COFFEE SF", 48: "FIN", 49: "840", 62: o.LifecycleID,
	}
	for de, v := range want {
		if got := strings.TrimSpace(field(t, m, de)); got != v {
			t.Errorf("DE%d = %q, want %q", de, got, v)
		}
	}
	var status, code string
	row := e.db.Owner.QueryRow(context.Background(), "select status, response_code from authorizations where lifecycle_id = $1", o.LifecycleID)
	if err := row.Scan(&status, &code); err != nil || status != "answered" || code != "00" {
		t.Errorf("stored row: status %q code %q err %v, want answered 00", status, code, err)
	}
}

func TestAuthorize_RefusalsNameNoCardNumber(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	ctx := context.Background()
	if _, err := e.sim.Authorize(ctx, sim.AuthRequest{PAN: "4111-secret-1111", Expiry: "2912", AmountMinor: 1, MerchantID: coffee}); !errors.Is(err, sim.ErrInvalid) || strings.Contains(err.Error(), "secret") {
		t.Errorf("bad pan: %v, want ErrInvalid without the number", err)
	}
	if _, err := e.sim.Authorize(ctx, sim.AuthRequest{PAN: testPAN, Expiry: "2912", AmountMinor: 1, MerchantID: "NOSUCH"}); !errors.Is(err, sim.ErrNotFound) {
		t.Errorf("unknown merchant: %v, want ErrNotFound", err)
	}
	if _, err := e.sim.Reverse(ctx, sim.ReverseRequest{LifecycleID: "000000000099999"}); !errors.Is(err, sim.ErrNotFound) {
		t.Errorf("unknown lifecycle: %v, want ErrNotFound", err)
	}
	if got := e.issuer.Received(); len(got) != 0 {
		t.Errorf("a refused request reached the issuer: %v", got)
	}
}

func TestReverse_NamesTheOriginalInDE90(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	o := e.auth(t, 450)
	total := int64(150)
	full, err := e.sim.Reverse(context.Background(), sim.ReverseRequest{LifecycleID: o.LifecycleID})
	if err != nil || full.ResponseCode != "00" {
		t.Fatalf("full reversal: %+v, %v", full, err)
	}
	partial, err := e.sim.Reverse(context.Background(), sim.ReverseRequest{LifecycleID: o.LifecycleID, NewTotalMinor: &total})
	if err != nil || partial.STAN == full.STAN {
		t.Fatalf("partial reversal: %+v, %v, want a new STAN", partial, err)
	}
	msgs := e.issuer.Messages()
	for i, m := range msgs[1:] {
		orig, err := iso8583.ParseOriginalData(field(t, m, 90))
		if err != nil || orig.MTI != "0100" || orig.STAN != o.STAN || orig.Time != "1205103015" || orig.AcquirerID != "00000"+acquirer {
			t.Errorf("reversal %d DE90 = %+v (%v), want the original 0100", i, orig, err)
		}
		if mti(m) != "0400" || field(t, m, 62) != o.LifecycleID {
			t.Errorf("reversal %d: MTI %s DE62 %s", i, mti(m), field(t, m, 62))
		}
	}
	if m, ok, err := iso8583.NewTotal(msgs[1]); err != nil || ok {
		t.Errorf("full reversal carries DE95 (%d, %v, %v)", m, ok, err)
	}
	if v, ok, err := iso8583.NewTotal(msgs[2]); err != nil || !ok || v != 150 {
		t.Errorf("partial reversal DE95 = %d, %v, %v, want 150", v, ok, err)
	}
}

func TestAuthorize_NoReply_SendsATimeoutReversalForTheSameLifecycle(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		if mti(req) == "0100" {
			return nil
		}
		reply, _ := iso8583.NewReply(req, "00")
		return reply
	}
	o := e.auth(t, 450)
	if !o.TimedOut || o.ResponseCode != "" || o.TimeoutReversalCode != "00" {
		t.Fatalf("outcome %+v, want a timeout answered by a 00 timeout reversal", o)
	}
	msgs := e.issuer.Messages()
	if len(msgs) != 2 || mti(msgs[0]) != "0100" || mti(msgs[1]) != "0400" || field(t, msgs[1], 62) != o.LifecycleID {
		t.Fatalf("issuer got %v, want the 0100 then a 0400 for its lifecycle", e.issuer.Received())
	}
	var status string
	if err := e.db.Owner.QueryRow(context.Background(), "select status from authorizations where lifecycle_id = $1", o.LifecycleID).Scan(&status); err != nil || status != "timed_out" {
		t.Errorf("authorization status %q (%v), want timed_out", status, err)
	}
}

func TestFaults_LoseReplies_SendsTheAuthorizationAndAReversal(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	e.sim.SetFaults(sim.Faults{LoseReplies: true})
	o := e.auth(t, 450)
	if !o.TimedOut || o.TimeoutReversalCode != "00" {
		t.Fatalf("outcome %+v, want a timeout and its reversal", o)
	}
	// The lost 0100 and the 0400 race on the wire, so only the set of messages is fixed.
	deadline := time.Now().Add(3 * time.Second)
	for len(e.issuer.Received()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := map[string]bool{}
	for _, m := range e.issuer.Messages() {
		got[mti(m)] = true
	}
	if !got["0100"] || !got["0400"] || len(e.issuer.Messages()) != 2 {
		t.Errorf("issuer got %v, want one 0100 and one 0400", e.issuer.Received())
	}
}

// The wait is longer than the reply timeout, so a wait inside the send would turn the approval into a timeout.
func TestFaults_SlowRepliesDelayTheReplyNotTheOutcome(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.sim.SetFaults(sim.Faults{SlowRepliesMS: 300})
	start := time.Now()
	o := e.auth(t, 450)
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Errorf("the reply came after %v, want at least 300ms", took)
	}
	if o.ResponseCode != "00" || o.ApprovalCode != "APPR01" || o.TimedOut {
		t.Fatalf("outcome %+v, want the issuer's 00 as without the switch", o)
	}
	if got := e.issuer.Received(); len(got) != 1 {
		t.Errorf("issuer got %v, want the one 0100 and no reversal", got)
	}
	var status string
	if err := e.db.Owner.QueryRow(context.Background(), "select status from authorizations where lifecycle_id = $1", o.LifecycleID).Scan(&status); err != nil || status != "answered" {
		t.Errorf("authorization status %q (%v), want answered", status, err)
	}
}

func TestFaults_DuplicateMessages_SendsTheSame0100Twice(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	e.sim.SetFaults(sim.Faults{DuplicateMessages: true})
	o := e.auth(t, 450)
	if o.ResponseCode != "00" || o.ApprovalCode != "APPR01" || o.TimedOut {
		t.Fatalf("outcome %+v, want the first reply's 00", o)
	}
	msgs := e.issuer.Messages()
	if len(msgs) != 2 {
		t.Fatalf("issuer got %v, want the 0100 twice", e.issuer.Received())
	}
	first, err := iso8583.Pack(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	if again, err := iso8583.Pack(msgs[1]); err != nil || string(again) != string(first) || field(t, msgs[1], 11) != o.STAN {
		t.Errorf("the copy differs from the first (%v): a duplicate must be byte-identical under STAN %s", err, o.STAN)
	}
}

func TestFaults_DuplicateMessages_NoCopyAfterATimeout(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		if mti(req) == "0100" {
			return nil
		}
		reply, _ := iso8583.NewReply(req, "00")
		return reply
	}
	e.sim.SetFaults(sim.Faults{DuplicateMessages: true})
	if o := e.auth(t, 450); !o.TimedOut || o.TimeoutReversalCode != "00" {
		t.Fatalf("outcome %+v, want a timeout and its reversal", o)
	}
	if got := e.issuer.Received(); len(got) != 2 || !strings.HasPrefix(got[0], "0100") || !strings.HasPrefix(got[1], "0400") {
		t.Errorf("issuer got %v, want one 0100 then the 0400: a 0100 is never resent after its timeout reversal", got)
	}
}

func TestReverse_NoReply_ResendsTheSameMessageThenGivesUp(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	o := e.auth(t, 450)
	e.issuer.Handle = nil
	r, err := e.sim.Reverse(context.Background(), sim.ReverseRequest{LifecycleID: o.LifecycleID})
	if err != nil || !r.TimedOut || r.ResponseCode != "" {
		t.Fatalf("reversal %+v, %v, want a timeout and no error", r, err)
	}
	var sent int
	for _, m := range e.issuer.Messages() {
		if mti(m) == "0400" && field(t, m, 11) == r.STAN {
			sent++
		}
	}
	if sent != 3 {
		t.Errorf("the 0400 went out %d times under STAN %s, want 3 identical sends", sent, r.STAN)
	}
	var status string
	if err := e.db.Owner.QueryRow(context.Background(), "select status from reversals where stan = $1", r.STAN).Scan(&status); err != nil || status != "unanswered" {
		t.Errorf("reversal status %q (%v), want unanswered", status, err)
	}
}

func run(t *testing.T, e *env, name string, params any) sim.ScenarioResult {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.sim.RunScenario(context.Background(), name, raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func TestScenario_ApprovedTap(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	res := run(t, e, "approved-tap", sim.ApprovedTapParams{Card: sim.Card{PAN: testPAN, Expiry: "2912"}})
	if len(res.Steps) != 1 || res.Steps[0].ResponseCode != "00" || field(t, e.issuer.Messages()[0], 4) != "450" {
		t.Errorf("result %+v, want one approved $4.50 tap", res)
	}
}

func TestScenario_DuplicateRequest_SendsOneMessageThreeTimes(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	res := run(t, e, "duplicate-request", sim.DuplicateRequestParams{Card: sim.Card{PAN: testPAN, Expiry: "2912"}})
	if len(res.Steps) != 3 {
		t.Fatalf("%d steps, want 3", len(res.Steps))
	}
	msgs := e.issuer.Messages()
	if len(msgs) != 3 {
		t.Fatalf("issuer got %d messages, want 3", len(msgs))
	}
	first, err := iso8583.Pack(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range msgs[1:] {
		again, err := iso8583.Pack(m)
		if err != nil || string(again) != string(first) {
			t.Errorf("message %d differs from the first (%v): a resend must be byte-identical", i+2, err)
		}
	}
	for _, s := range res.Steps {
		if s.LifecycleID != res.Steps[0].LifecycleID || s.STAN != res.Steps[0].STAN || s.ApprovalCode != "APPR01" {
			t.Errorf("step %+v differs from the first", s)
		}
	}
}

func TestScenario_RaceLastFunds_TwentyConcurrentTapsOnOwnLifecycles(t *testing.T) {
	e := newEnv(t, 5*time.Second)
	var approved atomic.Bool
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		code := "51"
		if approved.CompareAndSwap(false, true) {
			code = "00"
		}
		reply, _ := iso8583.NewReply(req, code)
		return reply
	}
	res := run(t, e, "race-last-funds", sim.RaceLastFundsParams{Card: sim.Card{PAN: testPAN, Expiry: "2912"}})
	counts, lifecycles := map[string]int{}, map[string]bool{}
	for _, s := range res.Steps {
		counts[s.ResponseCode]++
		lifecycles[s.LifecycleID] = true
	}
	if len(res.Steps) != 20 || counts["00"] != 1 || counts["51"] != 19 || len(lifecycles) != 20 {
		t.Errorf("%d steps, codes %v, %d lifecycles; want 20 steps, one 00, nineteen 51, 20 lifecycles", len(res.Steps), counts, len(lifecycles))
	}
}

func TestScenario_DeclineMatrix_EachTapTripsOneRuleInOrder(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	codes := []string{"14", "54", "62", "57", "61", "51", "12"}
	var n atomic.Int32
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		reply, _ := iso8583.NewReply(req, codes[n.Add(1)-1])
		return reply
	}
	card := func(pan string) sim.Card { return sim.Card{PAN: pan, Expiry: "2912"} }
	res := run(t, e, "decline-matrix", sim.DeclineMatrixParams{
		Plain: card(testPAN), Frozen: card("9999420000000020"), Blocked: card("9999420000000038"), Daily: card("9999420000000046"),
		AvailableMinor: 10000, DailyLimitMinor: 5000,
	})
	if len(res.Steps) != 7 {
		t.Fatalf("%d steps, want 7", len(res.Steps))
	}
	for i, s := range res.Steps {
		if s.ResponseCode != codes[i] || s.ExpectedCode != codes[i] {
			t.Errorf("step %d %s: code %s, expected %s, want %s", i, s.Name, s.ResponseCode, s.ExpectedCode, codes[i])
		}
	}
	m := e.issuer.Messages()
	checks := []struct {
		i      int
		de     int
		want   string
		reason string
	}{
		{1, 14, "2001", "an expired expiry on the plain card"},
		{1, 2, testPAN, "the plain card"},
		{2, 2, "9999420000000020", "the frozen card"},
		{3, 18, "7995", "the casino"},
		{3, 2, "9999420000000038", "the blocked-category card"},
		{4, 4, "5001", "one over the daily limit"},
		{4, 2, "9999420000000046", "the low-limit card"},
		{5, 4, "10001", "one over what is available"},
		{6, 49, "978", "euros"},
	}
	for _, c := range checks {
		if got := field(t, m[c.i], c.de); got != c.want {
			t.Errorf("tap %d DE%d = %q, want %q (%s)", c.i+1, c.de, got, c.want, c.reason)
		}
	}
	if got := field(t, m[0], 2); got == testPAN || len(got) != 16 {
		t.Errorf("the unknown card is %q, want a made-up 16-digit number", got)
	}
}

func TestScenario_Reversal_ReverseAgainThenLostReply(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	res := run(t, e, "reversal", sim.ReversalParams{Card: sim.Card{PAN: testPAN, Expiry: "2912"}})
	names := []string{"tap", "reversal", "reversal_again", "tap_reply_lost"}
	if len(res.Steps) != len(names) {
		t.Fatalf("%d steps, want %d", len(res.Steps), len(names))
	}
	for i, s := range res.Steps {
		if s.Name != names[i] {
			t.Errorf("step %d is %s, want %s", i, s.Name, names[i])
		}
	}
	tap, rev, again, lost := res.Steps[0], res.Steps[1], res.Steps[2], res.Steps[3]
	if tap.ResponseCode != "00" || rev.ResponseCode != "00" || again.ResponseCode != "00" || rev.LifecycleID != tap.LifecycleID || again.LifecycleID != tap.LifecycleID || rev.STAN == again.STAN {
		t.Errorf("tap %+v, reversal %+v, repeat %+v: want 00s on one lifecycle under two STANs", tap, rev, again)
	}
	if !lost.TimedOut || lost.TimeoutReversalCode != "00" || lost.LifecycleID == tap.LifecycleID {
		t.Errorf("lost-reply tap %+v, want a timeout on a fresh lifecycle with a 00 timeout reversal", lost)
	}
}

func TestScenario_UnknownNameAndBadParameters(t *testing.T) {
	e := newEnv(t, time.Second)
	ctx := context.Background()
	if _, err := e.sim.RunScenario(ctx, "nope", nil); !errors.Is(err, sim.ErrNotFound) {
		t.Errorf("unknown scenario: %v, want ErrNotFound", err)
	}
	for name, params := range map[string]string{
		"approved-tap":      `{"card":{"pan":"1"}}`,
		"race-last-funds":   `{"card":{"pan":"9999420000000012","expiry":"2912"},"taps":500}`,
		"decline-matrix":    `{}`,
		"duplicate-request": `{"surprise":1}`,
	} {
		if _, err := e.sim.RunScenario(ctx, name, json.RawMessage(params)); !errors.Is(err, sim.ErrInvalid) {
			t.Errorf("%s %s: %v, want ErrInvalid", name, params, err)
		}
	}
	if got := e.issuer.Received(); len(got) != 0 {
		t.Errorf("bad parameters reached the issuer: %v", got)
	}
}

// The checks of every card come before the first send, so a corrected retry does not replay the earlier taps.
func TestScenario_DeclineMatrix_BadLaterCardSendsNothing(t *testing.T) {
	e := newEnv(t, time.Second)
	params := `{"plain":{"pan":"9999420000000012","expiry":"2912"},"frozen":{"pan":"x"},"blocked_category":{"pan":"9999420000000038","expiry":"2912"},` +
		`"daily_limit":{"pan":"9999420000000046","expiry":"2912"},"available_minor":10000,"daily_limit_minor":5000}`
	if _, err := e.sim.RunScenario(context.Background(), "decline-matrix", json.RawMessage(params)); !errors.Is(err, sim.ErrInvalid) {
		t.Errorf("a bad frozen card: %v, want ErrInvalid", err)
	}
	if got := e.issuer.Received(); len(got) != 0 {
		t.Errorf("a bad card let earlier taps through: %v", got)
	}
}

// After a copy timed out and its timeout reversal went out, the 0100 is not sent again (ADR 0048).
func TestScenario_DuplicateRequest_StopsAfterATimeout(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		if mti(req) == "0100" {
			return nil
		}
		reply, _ := iso8583.NewReply(req, "00")
		return reply
	}
	res := run(t, e, "duplicate-request", sim.DuplicateRequestParams{Card: sim.Card{PAN: testPAN, Expiry: "2912"}})
	if len(res.Steps) != 1 || !res.Steps[0].TimedOut {
		t.Errorf("steps %+v, want one timed-out copy", res.Steps)
	}
	if got := e.issuer.Received(); len(got) != 2 {
		t.Errorf("issuer got %v, want the 0100 once and its timeout reversal", got)
	}
}

// A late answer does not move a row out of timed_out, and a late 0410 does not reopen an unanswered reversal.
func TestQueries_StateTransitionsAreGuarded(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.issuer.Handle = nil
	ctx := context.Background()
	o, err := e.sim.Authorize(ctx, sim.AuthRequest{PAN: testPAN, Expiry: "2912", AmountMinor: 450, MerchantID: coffee})
	if err != nil || !o.TimedOut || o.TimeoutReversalCode != "" {
		t.Fatalf("outcome %+v, %v, want a timeout whose reversal went unanswered", o, err)
	}
	q := db.New(e.db.AppPool(2))
	if err := q.AnswerAuthorization(ctx, db.AnswerAuthorizationParams{ResponseCode: "00", Now: time.Now(), LifecycleID: o.LifecycleID}); err != nil {
		t.Fatal(err)
	}
	var auth, rev, revSTAN string
	if err := e.db.Owner.QueryRow(ctx, "select stan from reversals where lifecycle_id = $1", o.LifecycleID).Scan(&revSTAN); err != nil {
		t.Fatal(err)
	}
	if err := q.AnswerReversal(ctx, db.AnswerReversalParams{ResponseCode: "00", Now: time.Now(), LifecycleID: o.LifecycleID, Stan: revSTAN}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Owner.QueryRow(ctx, "select status from authorizations where lifecycle_id = $1", o.LifecycleID).Scan(&auth); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Owner.QueryRow(ctx, "select status from reversals where lifecycle_id = $1", o.LifecycleID).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if auth != "timed_out" || rev != "unanswered" {
		t.Errorf("authorization %q, reversal %q after late answers, want timed_out and unanswered", auth, rev)
	}
}

func TestRunLoad_SendsRateTimesDurationRotatingThroughTheCards(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	res, err := e.sim.RunLoad(context.Background(), sim.LoadRequest{
		Cards:         []sim.LoadCard{{PAN: testPAN, Expiry: "2912"}, {PAN: otherCard, Expiry: "2912"}},
		RatePerSecond: 20, DurationSeconds: 1, AmountMinor: 250,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Planned != 20 || res.Sent != 20 || res.Approved != 20 || res.Errors != 0 || res.Declined != 0 {
		t.Fatalf("result %+v, want 20 planned, sent and approved", res)
	}
	for _, pan := range []string{testPAN, otherCard} {
		var n int
		if err := e.db.Owner.QueryRow(context.Background(),
			"select count(*) from authorizations where pan = $1 and amount_minor = 250 and merchant_id = 'SIMCOFFEE000001'", pan).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 10 {
			t.Errorf("%d taps on card %s, want 10 (the cards take turns)", n, pan[len(pan)-4:])
		}
	}
	if got := len(e.issuer.Received()); got != 20 {
		t.Errorf("the issuer got %d messages, want 20 0100s", got)
	}
}

func TestRunLoad_NoReplyIsAnError(t *testing.T) {
	e := newEnv(t, 100*time.Millisecond)
	e.issuer.Handle = nil
	res, err := e.sim.RunLoad(context.Background(), sim.LoadRequest{
		Cards: []sim.LoadCard{{PAN: testPAN, Expiry: "2912"}}, RatePerSecond: 4, DurationSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 4 || res.Errors != 4 || res.Approved != 0 {
		t.Errorf("result %+v, want 4 sent and 4 errors", res)
	}
}

func TestRunLoad_DeclinesAreCountedByCode(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	e.issuer.Handle = networksimtest.Decline("51")
	res, err := e.sim.RunLoad(context.Background(), sim.LoadRequest{
		Cards: []sim.LoadCard{{PAN: testPAN, Expiry: "2912"}}, RatePerSecond: 5, DurationSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Declined != 5 || res.Errors != 0 || res.ResponseCodes["51"] != 5 {
		t.Errorf("result %+v, want 5 declines with code 51 and no errors", res)
	}
}

// The gate reads these percentiles, so a run with a slow issuer must show the slowness and not 0.
func TestRunLoad_LatencyIsTheWaitForTheReply(t *testing.T) {
	e := newEnv(t, 2*time.Second)
	approve := networksimtest.Decline("00")
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		time.Sleep(50 * time.Millisecond)
		return approve(req)
	}
	res, err := e.sim.RunLoad(context.Background(), sim.LoadRequest{
		Cards: []sim.LoadCard{{PAN: testPAN, Expiry: "2912"}}, RatePerSecond: 5, DurationSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Latency.P50 < 50 || res.Latency.Max >= 2000 {
		t.Errorf("latency %+v, want a median of at least 50 ms and a maximum under the 2 s reply timeout", res.Latency)
	}
}

func TestRunLoad_UnknownMerchant_NothingIsSent(t *testing.T) {
	e := newEnv(t, time.Second)
	_, err := e.sim.RunLoad(context.Background(), sim.LoadRequest{
		Cards: []sim.LoadCard{{PAN: testPAN, Expiry: "2912"}}, RatePerSecond: 5, DurationSeconds: 1, MerchantID: "NOSUCHMERCHANT1",
	})
	if !errors.Is(err, sim.ErrNotFound) {
		t.Fatalf("err %v, want ErrNotFound", err)
	}
	if n := len(e.issuer.Received()); n != 0 {
		t.Errorf("%d messages sent for an unknown merchant, want none", n)
	}
}
