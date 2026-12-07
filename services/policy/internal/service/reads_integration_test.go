//go:build integration

package service_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/service"
)

func TestResolveCard_ByHMAC(t *testing.T) {
	e := newEnv(t)
	card := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	sub := e.d.SeedSpenderWith(policytest.SpenderOpts{Kind: "subaccount"})
	closed := e.d.SeedSpenderWith(policytest.SpenderOpts{Kind: "subaccount", Status: "closed"})

	for name, s := range map[string]policytest.Spender{"card": card, "sub-account": sub, "closed sub-account": closed} {
		resp, err := e.client.ResolveCard(ctxT(t), &policyv1.ResolveCardRequest{PanHmac: s.PanHMAC})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if resp.AccountId != s.AccountID.String() || resp.LedgerAccountId != s.LedgerAccountID.String() {
			t.Fatalf("%s: resp = %v, want account %s and ledger account %s", name, resp, s.AccountID, s.LedgerAccountID)
		}
	}

	_, err := e.client.ResolveCard(ctxT(t), &policyv1.ResolveCardRequest{PanHmac: []byte(strings.Repeat("z", 32))})
	if status.Code(err) != codes.NotFound || service.ReasonOf(err) != commonv1.Reason_REASON_CARD_NOT_FOUND {
		t.Fatalf("unknown card: err = %v (reason %s), want NotFound with CARD_NOT_FOUND", err, service.ReasonOf(err))
	}
	if _, err := e.client.ResolveCard(ctxT(t), &policyv1.ResolveCardRequest{PanHmac: []byte("short")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short hash: err = %v, want InvalidArgument", err)
	}
}

func TestGetDecision_ReturnsRuleResults(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	resp := e.mustAuthorize(tap(s, "L1", "000001", 500))

	d := e.decision(resp.DecisionId)

	want := []string{"card_known", "spender_active", "card_not_expired", "spender_not_expired", "currency_usd", "category_allowed",
		"merchant_allowed", "per_transaction_limit", "daily_limit"}
	if len(d.RuleResults) != len(want) {
		t.Fatalf("rule results = %v, want %d entries", d.RuleResults, len(want))
	}
	for i, r := range d.RuleResults {
		if r.Rule != want[i] || !r.Passed || r.Reason != commonv1.Reason_REASON_UNSPECIFIED {
			t.Fatalf("rule result %d = %v, want %s passed", i, r, want[i])
		}
	}
	if d.DecisionId != resp.DecisionId || d.LifecycleId != "L1" || d.Stan != "000001" || !d.Approved || d.Reason != commonv1.Reason_REASON_UNSPECIFIED {
		t.Fatalf("decision = %v", d)
	}
	if age := time.Since(d.CreatedAt.AsTime()); age < 0 || age > time.Minute {
		t.Fatalf("created_at = %s, want about now", d.CreatedAt.AsTime())
	}
}

func TestGetDecision_NeverCarriesTheCardHash(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))

	var leaked bool
	if err := e.d.Owner.QueryRow(ctxT(t), `select position(encode($1::bytea, 'hex') in rule_results::text) > 0 from decisions`, s.PanHMAC).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked {
		t.Fatal("rule_results holds the card hash")
	}
}

func TestGetDecision_Unknown_NotFound(t *testing.T) {
	e := newEnv(t)

	_, err := e.client.GetDecision(ctxT(t), &policyv1.GetDecisionRequest{DecisionId: uuid.NewString()})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("unknown id: err = %v, want NotFound", err)
	}
	_, err = e.client.GetDecision(ctxT(t), &policyv1.GetDecisionRequest{DecisionId: "not-a-uuid"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad id: err = %v, want InvalidArgument", err)
	}
}

func TestSubAccountEvents_ConsumedByPolicy(t *testing.T) {
	e := newEnv(t)
	state := &eventsv1.SubaccountState{
		SubaccountId: uuid.NewString(), AccountId: uuid.NewString(), LedgerAccountId: uuid.NewString(), Status: "active",
		PerTxnLimitMinor: 1000, DailyLimitMinor: 5000, Version: 1, CardPanHmac: []byte(strings.Repeat("s", 32)), CardExpiry: "3012",
	}
	if err := e.events.Handle(ctxT(t), newEvent(t, "subaccount.created", &eventsv1.SubaccountCreated{Subaccount: state})); err != nil {
		t.Fatal(err)
	}
	resp, err := e.client.ResolveCard(ctxT(t), &policyv1.ResolveCardRequest{PanHmac: state.CardPanHmac})
	if err != nil || resp.AccountId != state.AccountId || resp.LedgerAccountId != state.LedgerAccountId {
		t.Fatalf("ResolveCard = %v, %v; want account %s and ledger account %s", resp, err, state.AccountId, state.LedgerAccountId)
	}

	leftover := &eventsv1.SubaccountState{
		SubaccountId: uuid.NewString(), AccountId: state.AccountId, LedgerAccountId: uuid.NewString(), Status: "active",
		PerTxnLimitMinor: 1000, DailyLimitMinor: 5000, Version: 1, CardPanHmac: []byte(strings.Repeat("o", 32)), CardExpiry: "3012",
	}
	if err := e.events.Handle(ctxT(t), newEvent(t, "agent.created", &eventsv1.SubaccountCreated{Subaccount: leftover})); err != nil {
		t.Fatalf("a leftover agent.created: %v, want it skipped", err)
	}
	if n := e.d.Count(`select count(*) from spenders`); n != 1 {
		t.Fatalf("%d spenders, want 1: the leftover agent.created must add none", n)
	}
}
