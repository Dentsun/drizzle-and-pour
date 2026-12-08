//go:build integration

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

const otherPAN = "9999429876543210"

// twoCards makes policy resolve otherPAN to a second ledger account.
func (e *env) twoCards() {
	other := string(pan.Hash(testKey, otherPAN))
	e.policy.SetAuthorize(func(r *policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		if string(r.GetPanHmac()) == other {
			return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-2", LedgerAccountId: "ledger-2"}, nil
		}
		return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-1", LedgerAccountId: "ledger-1"}, nil
	})
}

func TestAuth_SecondBaseAuth_NewStan_Code05_NoFundsMove(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	first := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450, de48: "EST"}
	second := tap{lifecycle: lc(1), stan: stanOf(2), amount: 450, de48: "FIN"}
	if r := e.send(c, first.msg()); code(r) != "00" {
		t.Fatalf("first code %s, want 00", code(r))
	}

	reply := e.send(c, second.msg())

	if code(reply) != "05" || reply.GetField(38) != nil {
		t.Fatalf("second authorization: code %s, want 05 with no approval code", code(reply))
	}
	if e.ledger.Funds() != 1_000_000-450 || e.ledger.Held(lc(1)) != 450 {
		t.Errorf("funds %d held %d: the second authorization must not move money", e.ledger.Funds(), e.ledger.Held(lc(1)))
	}
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls, want 1: the second must be refused before policy", got)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls, want 1", got)
	}
	if e.rowCount() != 1 {
		t.Errorf("%d rows, want only the first", e.rowCount())
	}
}

func TestAuth_SecondBaseAuth_DoesNotVoidFirstHold(t *testing.T) {
	e := newEnv(t, 1_000_000, realOptions())
	c := e.client()
	if r := e.send(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}.msg()); code(r) != "00" {
		t.Fatalf("first code %s, want 00", code(r))
	}
	e.policy.SetDelay(120 * time.Millisecond) // would time out, were policy asked

	reply := e.send(c, tap{lifecycle: lc(1), stan: stanOf(2), amount: 450}.msg())

	if code(reply) != "05" {
		t.Fatalf("second authorization: code %s, want 05, not a timeout", code(reply))
	}
	e.policy.SetDelay(0)
	if n := e.h.VoidPending(context.Background()); n != 0 || len(e.ledger.Releases()) != 0 {
		t.Errorf("void loop finished %d rows, %d ledger releases: the first hold must stay", n, len(e.ledger.Releases()))
	}
	if e.ledger.Held(lc(1)) != 450 || e.ledger.HoldStatus(lc(1)) != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
		t.Errorf("held %d status %v", e.ledger.Held(lc(1)), e.ledger.HoldStatus(lc(1)))
	}
}

func TestAuth_ReturnedHoldOfAnotherAccount_Code05(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	// The ledger already holds this lifecycle for another account, so replaying hold:<lifecycle> returns that hold.
	_, err := e.ledgerClient.PlaceHold(context.Background(), &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: "hold:" + lc(1), AccountId: "ledger-2", LifecycleId: lc(1), Amount: &commonv1.Money{AmountMinor: 300, Currency: "USD"},
	})
	if err != nil {
		t.Fatal(err)
	}

	reply := e.send(e.client(), tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}.msg())

	if code(reply) != "05" {
		t.Fatalf("code %s, want 05", code(reply))
	}
	if rel := e.policy.Releases(); len(rel) != 1 {
		t.Errorf("policy releases %v, want the reservation given back", rel)
	}
	if row := e.row(tap{lifecycle: lc(1), stan: stanOf(1)}.key()); deref(row.ResponseCode) != "05" || row.HoldID != nil {
		t.Errorf("row %+v", row)
	}
}

func TestAuth_RetryAfterDecline_NewStan_Allowed(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	e.policy.Decline(commonv1.Reason_REASON_CARD_INACTIVE)
	if r := e.send(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}.msg()); code(r) != "62" {
		t.Fatalf("first code %s, want 62", code(r))
	}
	e.policy.SetAuthorize(nil)

	reply := e.send(c, tap{lifecycle: lc(1), stan: stanOf(2), amount: 450}.msg())

	if code(reply) != "00" {
		t.Errorf("retry after a decline: code %s, want 00", code(reply))
	}
}

func TestAuth_Increment_OtherCardOrNoBase_Code05(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.twoCards()
	c := e.client()
	if r := e.send(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 1000}.msg()); code(r) != "00" {
		t.Fatalf("base code %s", code(r))
	}

	foreign := e.send(c, tap{lifecycle: lc(1), stan: stanOf(2), amount: 500, de48: "INC", pan: otherPAN}.msg())
	orphan := e.send(c, tap{lifecycle: lc(2), stan: stanOf(3), amount: 500, de48: "INC"}.msg())

	if code(foreign) != "05" || code(orphan) != "05" {
		t.Fatalf("increment from another card %s, with no base %s, want 05 for both", code(foreign), code(orphan))
	}
	if len(e.ledger.Increments()) != 0 {
		t.Errorf("IncrementHold was called: %v", e.ledger.Increments())
	}
	if e.ledger.Held(lc(1)) != 1000 || e.ledger.Funds() != 1_000_000-1000 {
		t.Errorf("held %d funds %d: the card's own hold must not grow", e.ledger.Held(lc(1)), e.ledger.Funds())
	}
	if rel := e.policy.Releases(); len(rel) != 2 {
		t.Errorf("policy releases %v, want both reservations given back", rel)
	}
}

func TestAuth_StanReuse_ByAnotherTransaction_Code30(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	first := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	if r := e.send(c, first.msg()); code(r) != "00" {
		t.Fatalf("first code %s", code(r))
	}

	otherLifecycle := e.send(c, tap{lifecycle: lc(2), stan: stanOf(1), amount: 450}.msg())
	otherAmount := e.send(c, tap{lifecycle: lc(1), stan: stanOf(1), amount: 451}.msg())

	for name, r := range map[string]*moov.Message{"another lifecycle": otherLifecycle, "another amount": otherAmount} {
		if code(r) != "30" || r.GetField(38) != nil {
			t.Errorf("%s: code %s, want 30 and no approval code", name, code(r))
		}
	}
	if e.ledger.Funds() != 1_000_000-450 || e.rowCount() != 1 {
		t.Errorf("funds %d, %d rows: a reused STAN must change nothing", e.ledger.Funds(), e.rowCount())
	}
	// The real message still replays.
	if r := e.send(c, first.msg()); code(r) != "00" {
		t.Errorf("replay of the original: code %s, want 00", code(r))
	}
	// A reversal that reuses the dedupe key of another lifecycle's reversal is refused the same way.
	if r := e.send(c, reversal(lc(1), stanOf(9), -1)); code(r) != "00" {
		t.Fatalf("reversal code %s", code(r))
	}
	if r := e.send(c, reversal(lc(2), stanOf(9), -1)); code(r) != "30" {
		t.Errorf("reversal with a reused STAN for another lifecycle: code %s, want 30", code(r))
	}
}

func TestVoid_PanicInRelease_RowStaysPendingAndLoopSurvives(t *testing.T) {
	logs := captureLogs(t)
	e := newEnv(t, 1_000_000, roomyOptions())
	// A nil ledger client panics on its first call: a programming error that must not take the process down.
	broken, err := New(e.db.AppPool(2), e.db.AppPool(2), clock.System(), e.policyClient, nil, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	key := e.pendingVoid(1, 450)

	for range 2 {
		if n := broken.VoidPending(context.Background()); n != 0 {
			t.Fatalf("voided %d rows with a broken ledger client", n)
		}
	}

	if row := e.row(key); row.Status != statusVoidPending {
		t.Errorf("row status %s, want it left void_pending", row.Status)
	}
	if !strings.Contains(logs.String(), "void panic") || strings.Contains(logs.String(), testPAN) {
		t.Errorf("the panic must be logged without the card number: %s", logs.String())
	}
}

func TestHandle_UnsupportedMTI_NoReply(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	m := networkMessage("301", stanOf(1))
	m.MTI("0810")

	if reply := e.h.Handle(m); reply != nil {
		t.Errorf("reply %s to a message that is not a request, want none", mti(reply))
	}
}

func TestAuth_Concurrent_TwoStansOneLifecycle(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.policy.SetDelay(10 * time.Millisecond) // keeps the claims overlapping
	const n = 8
	taps := make([]tap, n)
	for i := range taps {
		taps[i] = tap{lifecycle: lc(1), stan: stanOf(i + 1), amount: 450}
	}

	codes := e.sendAllTaps(e.client(), taps)

	approved, refused := 0, 0
	for _, c := range codes {
		switch c {
		case "00":
			approved++
		case "05":
			refused++
		}
	}
	if approved != 1 || refused != n-1 {
		t.Errorf("codes %v: want exactly one 00 and %d 05", codes, n-1)
	}
	if got := len(e.ledger.PlaceHolds()); got != 1 {
		t.Errorf("%d PlaceHold calls, want 1", got)
	}
	if e.rowCount() != 1 || e.ledger.Funds() != 1_000_000-450 {
		t.Errorf("%d rows, funds %d: only the winner may leave a row and a hold", e.rowCount(), e.ledger.Funds())
	}
}
