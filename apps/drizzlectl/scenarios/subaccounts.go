package scenarios

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/jsonapi"
)

// SubAccounts: $100 split into sub-accounts A ($50) and B ($20), each create sent twice. A tap on a sub-account's card
// spends only that sub-account: A holds $35 while the main balance has $30 left, B declines the same tap with 51, and a
// $40 top-up for B is refused because the main balance cannot cover it.
var SubAccounts = Scenario{Name: "sub-accounts", Funding: 10000, NoCard: true, Run: subAccounts}

type subaccount struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Allocation struct {
		Status string `json:"status"`
	} `json:"allocation"`
	Balance struct {
		Posted    int64 `json:"posted_minor"`
		Held      int64 `json:"held_minor"`
		Available int64 `json:"available_minor"`
	} `json:"balance"`
}

// subaccountWithCard is the reply that creates a sub-account; the card number is in it only once.
type subaccountWithCard struct {
	Subaccount subaccount `json:"subaccount"`
	Card       Card       `json:"card"`
}

// activity is a sub-account's page of active holds and posted transactions.
type activity struct {
	Holds        []Hold `json:"holds"`
	Transactions []struct {
		Type        string `json:"type"`
		AmountMinor int64  `json:"amount_minor"`
	} `json:"transactions"`
}

func subAccounts(ctx context.Context, s Stack, a Account, _ Card) (r Result, err error) {
	cl, err := s.newClient(ctx, a)
	if err != nil {
		return r, err
	}
	create := func(name string, opening int64) (subaccountWithCard, error) {
		body := map[string]any{"name": name, "reference": uuid.NewString(), "opening_allocation_minor": opening}
		first, err := s.createSubaccount(ctx, cl, a, body, http.StatusCreated)
		if err != nil {
			return first, err
		}
		repeat, err := s.createSubaccount(ctx, cl, a, body, http.StatusOK)
		if err != nil {
			return first, err
		}
		if repeat.Subaccount.ID != first.Subaccount.ID || repeat.Card.Number != "" || repeat.Subaccount.Allocation.Status != "allocated" {
			return first, fmt.Errorf("the repeat of the create for %s answered sub-account %s, allocation %q, card number present %v; want %s, allocated and no number",
				name, repeat.Subaccount.ID, repeat.Subaccount.Allocation.Status, repeat.Card.Number != "", first.Subaccount.ID)
		}
		return first, nil
	}
	subA, err := create("A", 5000)
	if err != nil {
		return r, err
	}
	subB, err := create("B", 2000)
	if err != nil {
		return r, err
	}
	var page struct {
		Subaccounts []subaccount `json:"subaccounts"`
	}
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID)+"/sub-accounts", cl.Token, nil, &page); err != nil {
		return r, err
	}
	if len(page.Subaccounts) != 2 {
		return r, fmt.Errorf("%d sub-accounts on the account, want 2", len(page.Subaccounts))
	}
	for _, c := range []struct {
		name string
		id   string
		want int64
	}{{"A", subA.Subaccount.ID, 5000}, {"B", subB.Subaccount.ID, 2000}} {
		act, err := s.subaccountActivity(ctx, cl, c.id)
		if err != nil {
			return r, err
		}
		allocations, amount := 0, int64(0)
		for _, tx := range act.Transactions {
			if tx.Type == "subaccount_allocate" {
				allocations++
				amount = tx.AmountMinor
			}
		}
		if allocations != 1 || amount != c.want {
			return r, fmt.Errorf("sub-account %s has %d allocations (last %d), want exactly one of %d", c.name, allocations, amount, c.want)
		}
	}

	if err := s.Probe(ctx, subA.Card, 5001, CoffeeShop, "51"); err != nil {
		return r, err
	}
	if err := s.Probe(ctx, subB.Card, 3500, CoffeeShop, "51"); err != nil {
		return r, err
	}
	if r.LifecycleID, err = s.tap(ctx, subA.Card, 3500); err != nil {
		return r, fmt.Errorf("sub-account A: %w", err)
	}
	if _, err := s.tapAt(ctx, subB.Card, 3500, CoffeeShop, "51"); err != nil {
		return r, fmt.Errorf("sub-account B: %w", err)
	}
	refused := s.call(ctx, http.MethodPost, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(subB.Subaccount.ID)+"/allocations", cl.Token, map[string]any{"amount_minor": 4000}, nil)
	if err := wantRefused(refused, http.StatusUnprocessableEntity); err != nil {
		return r, fmt.Errorf("a $40 top-up for B with $30 on the main balance: %w", err)
	}
	if _, err := s.tapAt(ctx, subB.Card, 3500, CoffeeShop, "51"); err != nil {
		return r, fmt.Errorf("sub-account B after the refused top-up: %w", err)
	}

	if err := s.wantBalance(ctx, a, 3000, 0); err != nil {
		return r, err
	}
	if err := s.wantHolds(ctx, a); err != nil {
		return r, fmt.Errorf("main account: %w; the tap belongs to the sub-account", err)
	}
	if err := s.wantSubaccountHolds(ctx, cl, subA.Subaccount.ID, "A", Hold{r.LifecycleID, 3500}); err != nil {
		return r, err
	}
	if err := s.wantSubaccountHolds(ctx, cl, subB.Subaccount.ID, "B"); err != nil {
		return r, err
	}
	if err := s.wantSubaccountBalance(ctx, cl, subA.Subaccount.ID, "A", 5000, 3500); err != nil {
		return r, err
	}
	return r, s.wantSubaccountBalance(ctx, cl, subB.Subaccount.ID, "B", 2000, 0)
}

// createSubaccount creates a sub-account on the account as the API client and wants HTTP status want: 201 for a new
// one, which carries the card number, and 200 for a repeat of a finished create, which does not.
func (s Stack) createSubaccount(ctx context.Context, cl client, a Account, body map[string]any, want int) (subaccountWithCard, error) {
	var out subaccountWithCard
	got, err := jsonapi.CallStatus(ctx, s.HTTP, http.MethodPost, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID)+"/sub-accounts", cl.Token, "", body, &out)
	switch {
	case err != nil:
		return out, err
	case got != want:
		return out, fmt.Errorf("creating sub-account %v answered HTTP %d, want %d", body["name"], got, want)
	case want == http.StatusCreated && out.Card.Number == "":
		return out, fmt.Errorf("creating sub-account %v: the reply carried no card number", body["name"])
	}
	return out, nil
}

func (s Stack) getSubaccount(ctx context.Context, cl client, id string) (subaccount, error) {
	var out subaccount
	err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(id), cl.Token, nil, &out)
	return out, err
}

func (s Stack) subaccountActivity(ctx context.Context, cl client, id string) (activity, error) {
	var out activity
	err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(id)+"/transactions", cl.Token, nil, &out)
	return out, err
}

func (s Stack) allocate(ctx context.Context, cl client, id string, amountMinor int64) error {
	return s.call(ctx, http.MethodPost, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(id)+"/allocations", cl.Token, map[string]any{"amount_minor": amountMinor}, nil)
}

func (s Stack) patchSubaccount(ctx context.Context, cl client, id string, patch map[string]any) error {
	return s.call(ctx, http.MethodPatch, s.AccountsURL+"/v1/sub-accounts/"+url.PathEscape(id), cl.Token, patch, nil)
}

// wantSubaccountBalance checks a sub-account's posted and held minor units, and that available is their difference.
func (s Stack) wantSubaccountBalance(ctx context.Context, cl client, id, name string, posted, held int64) error {
	sub, err := s.getSubaccount(ctx, cl, id)
	if err != nil {
		return err
	}
	if b := sub.Balance; b.Posted != posted || b.Held != held || b.Available != posted-held {
		return fmt.Errorf("sub-account %s balance posted %d held %d available %d, want %d, %d, %d", name, b.Posted, b.Held, b.Available, posted, held, posted-held)
	}
	return nil
}

// wantSubaccountHolds checks a sub-account's active holds are exactly want, in any order.
func (s Stack) wantSubaccountHolds(ctx context.Context, cl client, id, name string, want ...Hold) error {
	act, err := s.subaccountActivity(ctx, cl, id)
	if err != nil {
		return err
	}
	if !sameHolds(act.Holds, want) {
		return fmt.Errorf("sub-account %s holds %+v, want %+v", name, act.Holds, want)
	}
	return nil
}
