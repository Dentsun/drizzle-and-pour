package scenarios

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

// OutsideMerchant: a shop that is not one of the simulator's stores charges an agent's card through the acquirer API,
// and the payment reaches the ledger the way a store's does, through the network's clearing file. A $35.00 session on
// agent A's $50.00 holds $35.00 on A and nothing on the main account; the token's second use is refused; the capture
// clears through the file and posts to A, leaving $15.00; closing A returns the $15.00 to the main balance.
var OutsideMerchant = Scenario{Name: "outside-merchant", Funding: 10000, NoCard: true, NeedsMerchantKey: true, Run: outsideMerchant}

const (
	// OutsideShop is the acquirer API's merchant (MCC 5651), Shop3 in the portfolio.
	OutsideShop = "SHOP30000000001"
	// MerchantKeysEnv lists the acquirer API's merchant keys as ID=key pairs separated by commas; network-sim reads it too.
	MerchantKeysEnv = "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS"
	// closingWithin covers accounts-api's closing job, which runs once a minute.
	closingWithin = 3 * time.Minute
)

// OutsideShopKey finds the outside shop's key in an `ID=key,ID=key` list. Its error never repeats the list.
func OutsideShopKey(list string) (string, error) {
	for _, pair := range strings.Split(list, ",") {
		if id, key, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && id == OutsideShop && key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("%s has no %s entry", MerchantKeysEnv, OutsideShop)
}

// acquirerAuthorization is the acquirer API's reply to an authorization.
type acquirerAuthorization struct {
	Approved     bool   `json:"approved"`
	ResponseCode string `json:"response_code"`
	ApprovalCode string `json:"approval_code"`
	LifecycleID  string `json:"lifecycle_id"`
}

func outsideMerchant(ctx context.Context, s Stack, a Account, _ Card) (r Result, err error) {
	cl, err := s.newClient(ctx, a)
	if err != nil {
		return r, err
	}
	sub, err := s.createSubaccount(ctx, cl, a, map[string]any{
		"name": "scenario", "reference": uuid.NewString(), "per_txn_limit_minor": 4000, "allowed_merchants": []string{OutsideShop},
	}, http.StatusCreated)
	if err != nil {
		return r, err
	}
	id, card := sub.Subaccount.ID, sub.Card
	if !pan.IsAgentCard(card.Number) {
		return r, fmt.Errorf("the sub-account's card is in range %.6s, want the agent range %s", card.Number, pan.AgentPrefix)
	}
	if err := s.allocate(ctx, cl, id, 5000); err != nil {
		return r, err
	}
	if err := s.Probe(ctx, card, 4500, OutsideShop, "61"); err != nil {
		return r, err
	}
	if err := s.wantSubaccountBalance(ctx, cl, id, "A", 5000, 0); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 5000, 0); err != nil {
		return r, err
	}

	token, session, auth, err := s.shopAuthorizes(ctx, card, 3500)
	if err != nil {
		return r, err
	}
	r.LifecycleID = auth.LifecycleID
	if err := s.wantSubaccountBalance(ctx, cl, id, "A", 5000, 3500); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 5000, 0); err != nil {
		return r, err
	}
	if err := s.wantTokenRejected(ctx, token, session, 450); err != nil {
		return r, err
	}
	if err := s.wantSubaccountBalance(ctx, cl, id, "A", 5000, 3500); err != nil {
		return r, err
	}

	if err := s.acquirerCall(ctx, http.StatusCreated, "/v1/acquirer/captures", map[string]any{"lifecycle_id": auth.LifecycleID, "amount_minor": 3500, "final": true}, nil); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantSubaccountBalance(ctx, cl, id, "A", 1500, 0); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 5000, 0); err != nil {
		return r, err
	}
	if err := s.wantHolds(ctx, a); err != nil {
		return r, err
	}
	if err := s.wantSubaccountHolds(ctx, cl, id, "A"); err != nil {
		return r, err
	}

	var closing subaccount
	if err := s.callWant(ctx, http.StatusAccepted, http.MethodDelete, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(id), cl.Token, nil, &closing); err != nil {
		return r, err
	}
	if closing.Status != "closing" {
		return r, fmt.Errorf("closing agent A answered status %q, want closing", closing.Status)
	}
	if err := s.await(ctx, "agent A closed and its remainder returned", closingWithin, func(ctx context.Context) (bool, error) {
		got, err := s.getSubaccount(ctx, cl, id)
		return got.Status == "closed", err
	}); err != nil {
		return r, err
	}
	if err := s.wantSubaccountBalance(ctx, cl, id, "A", 0, 0); err != nil {
		return r, err
	}
	return r, s.wantBalance(ctx, a, 6500, 0)
}

// shopAuthorizes swaps the card for a one-time token bound to the outside shop and a fresh checkout session, and
// authorizes amountMinor with it through the acquirer API. It fails unless the authorization is approved.
func (s Stack) shopAuthorizes(ctx context.Context, card Card, amountMinor int64) (token, session string, auth acquirerAuthorization, err error) {
	session = "cs_" + uuid.NewString()
	var tok struct {
		Token string `json:"token"`
	}
	body := map[string]any{
		"card": map[string]string{"number": card.Number, "expiry": card.Expiry},
		"allowance": map[string]any{
			"merchant_id": OutsideShop, "checkout_session_id": session, "max_amount_minor": amountMinor, "currency": "USD",
			"expires_at": s.Clock.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	// The token route is the card holder's wallet, not the shop, so it carries no merchant key.
	if err := s.callWant(ctx, http.StatusCreated, http.MethodPost, s.NetworkSimURL+"/v1/acquirer/payment_tokens", "", body, &tok); err != nil {
		return "", "", auth, err
	}
	if err := s.acquirerCall(ctx, http.StatusOK, "/v1/acquirer/authorizations", authorization(tok.Token, session, amountMinor), &auth); err != nil {
		return tok.Token, session, auth, err
	}
	if !auth.Approved || auth.ResponseCode != "00" || auth.LifecycleID == "" {
		return tok.Token, session, auth, fmt.Errorf("the shop's authorization of %d answered %+v, want approved with code 00 and a lifecycle", amountMinor, auth)
	}
	return tok.Token, session, auth, nil
}

func authorization(token, session string, amountMinor int64) map[string]any {
	return map[string]any{"token": token, "merchant_id": OutsideShop, "checkout_session_id": session, "amount_minor": amountMinor, "currency": "USD"}
}

// wantTokenRejected sends a used token again and wants the acquirer API's token_rejected, which it answers before any
// card message.
func (s Stack) wantTokenRejected(ctx context.Context, token, session string, amountMinor int64) error {
	err := s.acquirerCall(ctx, http.StatusOK, "/v1/acquirer/authorizations", authorization(token, session, amountMinor), nil)
	if err := wantRefused(err, http.StatusUnprocessableEntity); err != nil {
		return fmt.Errorf("reusing the token: %w", err)
	}
	if code := refusalCode(err); code != "token_rejected" {
		return fmt.Errorf("reusing the token answered %q, want token_rejected", code)
	}
	return nil
}

// acquirerCall posts to the acquirer API as the outside shop, with its key, and wants HTTP status want.
func (s Stack) acquirerCall(ctx context.Context, want int, path string, in, out any) error {
	return s.callWant(ctx, want, http.MethodPost, s.NetworkSimURL+path, s.MerchantKey, in, out)
}
