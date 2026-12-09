package cli

import (
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday/closedaytest"
)

func reply(status int, body any) scriptedReply { return scriptedReply{status, body} }

// answers makes network-sim answer each card number's taps with its codes in turn, the last repeating.
func (e *env) answers(codes map[string][]string) {
	var mu sync.Mutex
	e.answerFor = func(pan string) string {
		mu.Lock()
		defer mu.Unlock()
		q := codes[pan]
		if len(q) == 0 {
			return "14"
		}
		if len(q) > 1 {
			codes[pan] = q[1:]
		}
		return q[0]
	}
}

// moneyEnv is a fake stack for a scenario that brings its own cards: no card is issued or probed on the main account.
func moneyEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.pour = &closedaytest.Pour{}
	return e
}

// apiClient scripts an API client whose secret and token the scenario must never print.
func (e *env) apiClient() (secret, token string) {
	secret, token = uuid.NewString(), uuid.NewString()
	e.on("POST /v1/api-clients", reply(201, map[string]any{"id": "cl-1", "status": "active", "scopes": []string{"sub-accounts"}, "secret": secret}),
		reply(201, map[string]any{"id": "cl-1", "status": "active", "scopes": []string{"sub-accounts"}}))
	e.on("POST /v1/oauth/token", reply(200, map[string]any{"access_token": token, "token_type": "Bearer"}))
	return secret, token
}

func subaccount(id string, posted, held int64, status string) map[string]any {
	return map[string]any{"id": id, "status": status, "allocation": map[string]any{"status": "allocated"},
		"balance": map[string]any{"posted_minor": posted, "held_minor": held, "available_minor": posted - held}}
}

func withCard(sub map[string]any, number string) map[string]any {
	return map[string]any{"subaccount": sub, "card": map[string]any{"id": "card-" + number, "number": number, "expiry": "2912"}}
}

func (e *env) mustPassShowingNone(name string, secrets ...string) {
	e.t.Helper()
	if code := e.run("scenario", name); code != 0 {
		e.t.Fatalf("exit %d: %s", code, e.err.String())
	}
	e.mustNotShow("scenario "+name, append(secrets, e.session, e.password)...)
}

func (e *env) noMainCard() {
	e.t.Helper()
	if n := len(e.calls("POST", "/v1/accounts/acct-1/cards")); n != 0 {
		e.t.Errorf("%d cards issued on the main account, want none: the scenario brings its own", n)
	}
}

func TestScenarioCLI_BankTransferTwice_SendsOneKeyTwiceAndCreditsOnce(t *testing.T) {
	e := moneyEnv(t)
	e.on("PUT /v1/faults", reply(200, map[string]any{}))
	e.on("POST /v1/transfers", reply(201, map[string]any{"id": "tr-1", "status": "delivered"}), reply(200, map[string]any{"id": "tr-1", "status": "delivered"}))
	e.balances = [][2]int64{{10000, 0}}
	e.holds = [][]map[string]any{{}}
	e.mustPassShowingNone("bank-transfer-twice")
	e.noMainCard()
	if n := e.ledger.Postings(); n != 0 {
		t.Errorf("%d ledger postings, want none: the bank's transfer is the only credit", n)
	}
	tr := e.calls("POST", "/v1/transfers")
	if len(tr) != 2 || tr[0].idem == "" || tr[1].idem != tr[0].idem || tr[0].body["amount_minor"] != float64(10000) || tr[0].body["account_id"] != "acct-1" {
		t.Errorf("transfers %+v, want 10000 for acct-1 sent twice under one key", tr)
	}
	faults := e.calls("PUT", "/v1/faults")
	if len(faults) != 2 || faults[0].body["duplicate_webhook"] != true || len(faults[1].body) != 0 {
		t.Errorf("fault puts %+v, want duplicate_webhook on, then every switch off", faults)
	}
}

func TestScenarioCLI_BankTransferTwice_FailsWhenTheRepeatIsANewTransferAndStillClearsTheFault(t *testing.T) {
	e := moneyEnv(t)
	e.on("PUT /v1/faults", reply(200, map[string]any{}))
	e.on("POST /v1/transfers", reply(201, map[string]any{"id": "tr-1"}), reply(201, map[string]any{"id": "tr-2"}))
	if code := e.run("scenario", "bank-transfer-twice"); code != 1 || !strings.Contains(e.err.String(), "tr-2") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the second transfer", code, e.err.String())
	}
	if faults := e.calls("PUT", "/v1/faults"); len(faults) != 2 || len(faults[1].body) != 0 {
		t.Errorf("fault puts %+v, want the switches cleared after the failure", faults)
	}
}

func TestScenarioCLI_DayClose_SettlesTwoDaysAndChecksTheNetworkWasPaid(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06", "2026-12-07"}, [][2]int64{{16830, 0}, {13890, 0}}, [][]map[string]any{{}})
	e.interchange = "off"
	e.nets = map[string]int64{"2026-12-06": 3122, "2026-12-07": 2889}
	e.pour.Nets, e.pour.TxHash = e.nets, "0xabc"
	e.on("GET /v1/settlements/2026-12-07", reply(200, map[string]any{"settled": false}), reply(200, map[string]any{"settled": true, "net_minor": 2889, "tx_hash": "0xABC"}))
	e.mustPass("day-close")
	if f := e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor(); f != 20000 {
		t.Errorf("funded %d, want 20000", f)
	}
	var amounts []any
	for _, tap := range e.calls("POST", "/v1/authorizations")[1:] {
		amounts = append(amounts, tap.body["amount_minor"])
	}
	if len(amounts) != 3 || amounts[0] != float64(3170) || amounts[1] != float64(1230) || amounts[2] != float64(2210) {
		t.Errorf("taps %v after the probe, want 3170, then 1230 and 2210", amounts)
	}
	if refunds := e.calls("POST", "/v1/refunds"); len(refunds) != 1 || refunds[0].body["amount_minor"] != float64(500) {
		t.Errorf("refunds %+v, want one of 500 on the first day's purchase", refunds)
	}
	if modes := e.calls("PUT", "/v1/interchange"); len(modes) != 2 || modes[0].body["mode"] != "rules" || modes[1].body["mode"] != "off" {
		t.Errorf("interchange puts %+v, want rules, then off again", modes)
	}
	if len(e.pour.Closed) != 2 {
		t.Errorf("pour closed %v, want two days", e.pour.Closed)
	}
}

func TestScenarioCLI_DayClose_FailsWhenTheNetworkWasPaidByAnotherTransfer(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06", "2026-12-07"}, [][2]int64{{16830, 0}, {13890, 0}}, [][]map[string]any{{}})
	e.nets = map[string]int64{"2026-12-07": 2889}
	e.pour.Nets, e.pour.TxHash = e.nets, "0xabc"
	e.on("GET /v1/settlements/2026-12-07", reply(200, map[string]any{"settled": true, "net_minor": 2889, "tx_hash": "0xdef"}))
	if code := e.run("scenario", "day-close"); code != 1 || !strings.Contains(e.err.String(), "0xdef") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the other transfer", code, e.err.String())
	}
}

func TestScenarioCLI_APIClient_ShowsTheSecretOnceAndRevokes(t *testing.T) {
	e := moneyEnv(t)
	secret, token := e.apiClient()
	e.on("POST /v1/oauth/token", reply(200, map[string]any{"access_token": token}), reply(401, map[string]any{"reason": "invalid_client"}))
	e.on("POST /v1/accounts/acct-1/sub-accounts", reply(201, withCard(subaccount("sub-1", 0, 0, "active"), "9999430000000011")))
	e.on("POST /v1/accounts/acct-1/cards", reply(403, map[string]any{"reason": "insufficient_scope"}))
	e.on("GET /v1/api-clients", reply(200, map[string]any{"api_clients": []map[string]any{{"id": "cl-1", "status": "active"}}}))
	e.on("DELETE /v1/api-clients/cl-1", reply(200, map[string]any{"id": "cl-1", "status": "revoked"}))
	e.mustPassShowingNone("api-client", secret, token)
	if n := e.ledger.Postings(); n != 0 {
		t.Errorf("%d ledger postings, want none", n)
	}
	creates := e.calls("POST", "/v1/api-clients")
	if len(creates) != 2 || creates[0].idem == "" || creates[1].idem != creates[0].idem {
		t.Errorf("client creates %+v, want two under one key", creates)
	}
	if sub := e.calls("POST", "/v1/accounts/acct-1/sub-accounts"); len(sub) != 1 || sub[0].bearer != token {
		t.Errorf("sub-account creates %+v, want one with the client's token", sub)
	}
	if card := e.calls("POST", "/v1/accounts/acct-1/cards"); len(card) != 1 || card[0].bearer != token {
		t.Errorf("card issues %+v, want one refused try with the client's token", card)
	}
	if n := len(e.calls("POST", "/v1/oauth/token")); n != 2 {
		t.Errorf("%d token exchanges, want one before and one after the revoke", n)
	}
}

func TestScenarioCLI_APIClient_FailsWhenTheListCarriesTheSecretWithoutPrintingIt(t *testing.T) {
	e := moneyEnv(t)
	secret, token := e.apiClient()
	e.on("POST /v1/accounts/acct-1/sub-accounts", reply(201, withCard(subaccount("sub-1", 0, 0, "active"), "9999430000000011")))
	e.on("POST /v1/accounts/acct-1/cards", reply(403, map[string]any{"reason": "insufficient_scope"}))
	e.on("GET /v1/api-clients", reply(200, map[string]any{"api_clients": []map[string]any{{"id": "cl-1", "secret": secret}}}))
	if code := e.run("scenario", "api-client"); code != 1 || !strings.Contains(e.err.String(), "secret") {
		t.Errorf("exit %d, stderr %q; want exit 1 saying the list carries the secret", code, e.err.String())
	}
	e.mustNotShow("api-client", secret, token)
	if n := len(e.calls("DELETE", "/v1/api-clients/cl-1")); n != 0 {
		t.Errorf("%d revokes, want the run to stop at the list", n)
	}
}

const (
	cardA = "9999430000000011"
	cardB = "9999430000000022"
)

func TestScenarioCLI_SubAccounts_SpendsOnlyTheTappedSubaccount(t *testing.T) {
	e := moneyEnv(t)
	_, token := e.apiClient()
	e.on("POST /v1/accounts/acct-1/sub-accounts",
		reply(201, withCard(subaccount("sub-a", 5000, 0, "active"), cardA)), reply(200, map[string]any{"subaccount": subaccount("sub-a", 5000, 0, "active")}),
		reply(201, withCard(subaccount("sub-b", 2000, 0, "active"), cardB)), reply(200, map[string]any{"subaccount": subaccount("sub-b", 2000, 0, "active")}))
	e.on("GET /v1/accounts/acct-1/sub-accounts", reply(200, map[string]any{"subaccounts": []any{subaccount("sub-a", 5000, 0, "active"), subaccount("sub-b", 2000, 0, "active")}}))
	allocA := []map[string]any{{"type": "subaccount_allocate", "amount_minor": 5000}}
	e.on("GET /v1/sub-accounts/sub-a/transactions", reply(200, map[string]any{"holds": []any{}, "transactions": allocA}),
		reply(200, map[string]any{"holds": []any{hold(lifecycle, 3500)}, "transactions": allocA}))
	e.on("GET /v1/sub-accounts/sub-b/transactions", reply(200, map[string]any{"holds": []any{}, "transactions": []map[string]any{{"type": "subaccount_allocate", "amount_minor": 2000}}}))
	e.on("POST /v1/sub-accounts/sub-b/allocations", reply(422, map[string]any{"reason": "insufficient_funds"}))
	e.on("GET /v1/sub-accounts/sub-a", reply(200, subaccount("sub-a", 5000, 3500, "active")))
	e.on("GET /v1/sub-accounts/sub-b", reply(200, subaccount("sub-b", 2000, 0, "active")))
	e.answers(map[string][]string{cardA: {"51", "00"}, cardB: {"51"}})
	e.balances = [][2]int64{{3000, 0}}
	e.holds = [][]map[string]any{{}}
	e.mustPassShowingNone("sub-accounts", token)
	e.noMainCard()
	if f := e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor(); f != 10000 {
		t.Errorf("funded %d, want 10000", f)
	}
	creates := e.calls("POST", "/v1/accounts/acct-1/sub-accounts")
	if len(creates) != 4 || creates[0].body["reference"] != creates[1].body["reference"] || creates[2].body["reference"] != creates[3].body["reference"] ||
		creates[0].body["opening_allocation_minor"] != float64(5000) || creates[2].body["opening_allocation_minor"] != float64(2000) {
		t.Errorf("sub-account creates %+v, want A with 5000 and B with 2000, each sent twice", creates)
	}
	if top := e.calls("POST", "/v1/sub-accounts/sub-b/allocations"); len(top) != 1 || top[0].body["amount_minor"] != float64(4000) {
		t.Errorf("allocations %+v, want one refused top-up of 4000 for B", top)
	}
}

func TestScenarioCLI_SubAccounts_FailsWhenBSpendsAsWell(t *testing.T) {
	e := moneyEnv(t)
	e.apiClient()
	e.on("POST /v1/accounts/acct-1/sub-accounts",
		reply(201, withCard(subaccount("sub-a", 5000, 0, "active"), cardA)), reply(200, map[string]any{"subaccount": subaccount("sub-a", 5000, 0, "active")}),
		reply(201, withCard(subaccount("sub-b", 2000, 0, "active"), cardB)), reply(200, map[string]any{"subaccount": subaccount("sub-b", 2000, 0, "active")}))
	e.on("GET /v1/accounts/acct-1/sub-accounts", reply(200, map[string]any{"subaccounts": []any{subaccount("sub-a", 5000, 0, "active"), subaccount("sub-b", 2000, 0, "active")}}))
	e.on("GET /v1/sub-accounts/sub-a/transactions", reply(200, map[string]any{"transactions": []map[string]any{{"type": "subaccount_allocate", "amount_minor": 5000}}}))
	e.on("GET /v1/sub-accounts/sub-b/transactions", reply(200, map[string]any{"transactions": []map[string]any{{"type": "subaccount_allocate", "amount_minor": 2000}}}))
	e.answers(map[string][]string{cardA: {"51", "00"}, cardB: {"51", "00"}})
	if code := e.run("scenario", "sub-accounts"); code != 1 || !strings.Contains(e.err.String(), "51") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the 51 that B should have answered", code, e.err.String())
	}
}

// agentRulesEnv scripts one agent sub-account with 4000 allocated and nothing held.
func agentRulesEnv(t *testing.T, codes ...string) *env {
	e := moneyEnv(t)
	e.apiClient()
	e.on("POST /v1/accounts/acct-1/sub-accounts", reply(201, withCard(subaccount("sub-1", 0, 0, "active"), cardA)))
	e.on("POST /v1/sub-accounts/sub-1/allocations", reply(201, map[string]any{"status": "allocated"}))
	e.on("GET /v1/sub-accounts/sub-1", reply(200, subaccount("sub-1", 4000, 0, "active")))
	e.on("PATCH /v1/sub-accounts/sub-1", reply(200, subaccount("sub-1", 4000, 0, "active")))
	e.answers(map[string][]string{cardA: codes})
	return e
}

func TestScenarioCLI_AgentRules_DeclinesInOrderAndHoldsNothing(t *testing.T) {
	e := agentRulesEnv(t, "57", "61", "62", "54")
	e.mustPassShowingNone("agent-rules")
	create := e.calls("POST", "/v1/accounts/acct-1/sub-accounts")
	if len(create) != 1 || create[0].body["per_txn_limit_minor"] != float64(1000) || create[0].body["expires_at"] != "2026-12-05T12:00:50Z" {
		t.Errorf("create %+v, want a 1000 limit and an expiry 50 seconds after the clock's now", create)
	}
	if merchants, _ := create[0].body["allowed_merchants"].([]any); len(merchants) != 1 || merchants[0] != "SIMCOFFEE000001" {
		t.Errorf("allowed merchants %v, want only the coffee shop", create[0].body["allowed_merchants"])
	}
	patches := e.calls("PATCH", "/v1/sub-accounts/sub-1")
	if len(patches) != 2 || patches[0].body["status"] != "frozen" || patches[1].body["status"] != "active" {
		t.Errorf("patches %+v, want frozen, then active", patches)
	}
	taps := e.calls("POST", "/v1/authorizations")
	if len(taps) != 4 || taps[0].body["merchant_id"] != "SIMGROCER000001" || taps[1].body["amount_minor"] != float64(2000) {
		t.Errorf("taps %+v, want the grocer probe, then 2000 at the coffee shop", taps)
	}
}

func TestScenarioCLI_AgentRules_FailsWhenAnAmountOverTheLimitIsApproved(t *testing.T) {
	e := agentRulesEnv(t, "57", "00")
	if code := e.run("scenario", "agent-rules"); code != 1 || !strings.Contains(e.err.String(), "61") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the 61 it expected", code, e.err.String())
	}
}

// outsideMerchantEnv scripts an agent card the outside shop charges through the acquirer API.
func outsideMerchantEnv(t *testing.T, number string) *env {
	e := cardEnv(t, []string{"2026-12-06"}, [][2]int64{{5000, 0}, {5000, 0}, {5000, 0}, {6500, 0}}, [][]map[string]any{{}})
	e.apiClient()
	e.on("POST /v1/accounts/acct-1/sub-accounts", reply(201, withCard(subaccount("sub-1", 0, 0, "active"), number)))
	e.on("POST /v1/sub-accounts/sub-1/allocations", reply(201, map[string]any{"status": "allocated"}))
	e.on("GET /v1/sub-accounts/sub-1", reply(200, subaccount("sub-1", 5000, 0, "active")), reply(200, subaccount("sub-1", 5000, 3500, "active")),
		reply(200, subaccount("sub-1", 5000, 3500, "active")), reply(200, subaccount("sub-1", 1500, 0, "active")),
		reply(200, subaccount("sub-1", 1500, 0, "closing")), reply(200, subaccount("sub-1", 0, 0, "closed")))
	e.on("GET /v1/sub-accounts/sub-1/transactions", reply(200, map[string]any{"holds": []any{}}))
	e.on("POST /v1/acquirer/payment_tokens", reply(201, map[string]any{"token": "tok_1"}))
	e.on("POST /v1/acquirer/authorizations", reply(200, map[string]any{"approved": true, "response_code": "00", "approval_code": "A1B2C3", "lifecycle_id": "lc-shop"}),
		reply(422, map[string]any{"error": "token_rejected"}))
	e.on("POST /v1/acquirer/captures", reply(201, map[string]any{"capture_id": "cap-1", "business_date": "2026-12-06"}))
	e.on("DELETE /v1/sub-accounts/sub-1", reply(202, subaccount("sub-1", 1500, 0, "closing")))
	e.answers(map[string][]string{number: {"61"}})
	return e
}

func TestScenarioCLI_OutsideMerchant_ChargesTheAgentThroughTheAcquirerAPI(t *testing.T) {
	e := outsideMerchantEnv(t, cardA)
	e.mustPassShowingNone("outside-merchant", e.merchantKey)
	e.noMainCard()
	tok := e.calls("POST", "/v1/acquirer/payment_tokens")
	if len(tok) != 1 || tok[0].bearer != "" {
		t.Fatalf("token requests %+v, want one, without the merchant's key", tok)
	}
	auths := e.calls("POST", "/v1/acquirer/authorizations")
	if len(auths) != 2 || auths[0].bearer != e.merchantKey || auths[0].body["token"] != "tok_1" || auths[1].body["token"] != "tok_1" || auths[0].body["merchant_id"] != "SHOP30000000001" {
		t.Errorf("acquirer authorizations %+v, want two with the one token under the shop's key", auths)
	}
	caps := e.calls("POST", "/v1/acquirer/captures")
	if len(caps) != 1 || caps[0].bearer != e.merchantKey || caps[0].body["lifecycle_id"] != "lc-shop" || caps[0].body["amount_minor"] != float64(3500) {
		t.Errorf("captures %+v, want one of 3500 on the shop's lifecycle under its key", caps)
	}
	if len(e.calls("DELETE", "/v1/sub-accounts/sub-1")) != 1 || len(e.pour.Closed) != 1 {
		t.Errorf("want the agent closed after one day close; pour closed %v", e.pour.Closed)
	}
	if !strings.Contains(e.out.String(), "lifecycle_id lc-shop") {
		t.Errorf("output %q, want the shop's lifecycle", e.out.String())
	}
}

func TestScenarioCLI_OutsideMerchant_FailsOnACardOutsideTheAgentRange(t *testing.T) {
	e := outsideMerchantEnv(t, "4000000000000099")
	if code := e.run("scenario", "outside-merchant"); code != 1 || !strings.Contains(e.err.String(), "agent") {
		t.Errorf("exit %d, stderr %q; want exit 1 saying the card is not an agent's", code, e.err.String())
	}
}

func TestScenarioCLI_OutsideMerchant_NeedsTheShopsKeyBeforeAnyRequest(t *testing.T) {
	e := outsideMerchantEnv(t, cardA)
	e.vars["DRIZZLE_NETWORK_SIM_MERCHANT_KEYS"] = "SIMCOFFEE000001=" + e.merchantKey
	if code := e.run("scenario", "outside-merchant"); code != 1 || !strings.Contains(e.err.String(), "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the variable", code, e.err.String())
	}
	e.mustNotShow("outside-merchant", e.merchantKey)
	if len(e.requests) != 0 {
		t.Errorf("%d requests, want none without the key", len(e.requests))
	}
}
