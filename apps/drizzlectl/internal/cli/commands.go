package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
)

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type card struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Expiry string `json:"expiry"`
}

func credentialFlags(name string, args []string) (credentials, error) {
	var c credentials
	_, err := flags(name, args, []string{"email", "password"}, func(fs *flag.FlagSet) {
		fs.StringVar(&c.Email, "email", "", "")
		fs.StringVar(&c.Password, "password", "", "")
	})
	return c, err
}

// signup creates a customer. The key comes from the email, so a retry after a lost reply replays the stored reply.
func (a *app) signup(ctx context.Context, args []string) error {
	creds, err := credentialFlags("signup", args)
	if err != nil {
		return err
	}
	sum := sha256sum(creds.Email)
	var out struct {
		CustomerID string `json:"customer_id"`
		AccountID  string `json:"account_id"`
	}
	if err := a.call(ctx, "POST", a.accountsURL+"/v1/customers", "", "signup:"+sum, creds, &out); err != nil {
		return err
	}
	a.printf("customer_id %s\naccount_id %s\n", out.CustomerID, out.AccountID)
	return nil
}

func (a *app) login(ctx context.Context, args []string) error {
	creds, err := credentialFlags("login", args)
	if err != nil {
		return err
	}
	jwt, err := a.openSession(ctx, creds)
	if err != nil {
		return err
	}
	if err := a.saveSession(jwt); err != nil {
		return err
	}
	a.printf("logged in; session saved to %s\n", a.sessionPath())
	return nil
}

func (a *app) openSession(ctx context.Context, creds credentials) (string, error) {
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := a.call(ctx, "POST", a.accountsURL+"/v1/sessions", "", "", creds, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("the login reply carried no session")
	}
	return out.AccessToken, nil
}

// issueCard issues a card with a fresh key: a retry after a lost reply issues a second card.
func (a *app) issueCard(ctx context.Context, bearer, account string) (card, error) {
	var c card
	err := a.call(ctx, "POST", a.accountsURL+"/v1/accounts/"+url.PathEscape(account)+"/cards", bearer, uuid.NewString(), nil, &c)
	return c, err
}

func (a *app) cardIssue(ctx context.Context, args []string) error {
	var account string
	if _, err := flags("card issue", args, []string{"account"}, func(fs *flag.FlagSet) { fs.StringVar(&account, "account", "", "") }); err != nil {
		return err
	}
	bearer, err := a.loadSession()
	if err != nil {
		return err
	}
	c, err := a.issueCard(ctx, bearer, account)
	if err != nil {
		return err
	}
	a.printf("card_id %s\nnumber %s\nexpiry %s\n", c.ID, c.Number, c.Expiry)
	return nil
}

func (a *app) subaccountCreate(ctx context.Context, args []string) error {
	var account, name, ref, allocate string
	if _, err := flags("sub-account create", args, []string{"account", "name", "ref"}, func(fs *flag.FlagSet) {
		fs.StringVar(&account, "account", "", "")
		fs.StringVar(&name, "name", "", "")
		fs.StringVar(&ref, "ref", "", "")
		fs.StringVar(&allocate, "allocate", "", "")
	}); err != nil {
		return err
	}
	body := struct {
		Name       string `json:"name"`
		Reference  string `json:"reference"`
		Allocation *int64 `json:"opening_allocation_minor,omitempty"`
	}{Name: name, Reference: ref}
	if allocate != "" {
		cents, err := ParseAmount(allocate)
		if err != nil {
			return usageError{"sub-account create: " + err.Error()}
		}
		body.Allocation = &cents
	}
	bearer, err := a.loadSession()
	if err != nil {
		return err
	}
	var out struct {
		Subaccount struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			Allocation struct {
				Status string `json:"status"`
			} `json:"allocation"`
		} `json:"subaccount"`
		Card card `json:"card"`
	}
	// The route is keyed by reference, so no Idempotency-Key is sent.
	if err := a.call(ctx, "POST", a.accountsURL+"/v1/accounts/"+url.PathEscape(account)+"/sub-accounts", bearer, "", body, &out); err != nil {
		return err
	}
	a.printf("subaccount_id %s\nstatus %s\nallocation %s\n", out.Subaccount.ID, out.Subaccount.Status, out.Subaccount.Allocation.Status)
	if out.Card.Number != "" { // a repeat of a finished sub-account has no number
		a.printf("number %s\nexpiry %s\n", out.Card.Number, out.Card.Expiry)
	}
	return nil
}

func (a *app) fund(ctx context.Context, args []string) error {
	var account, amount, key, reason, by, via string
	fs, err := flags("fund", args, []string{"account", "amount", "key"}, func(fs *flag.FlagSet) {
		fs.StringVar(&account, "account", "", "")
		fs.StringVar(&amount, "amount", "", "")
		fs.StringVar(&key, "key", "", "")
		fs.StringVar(&reason, "reason", "operator funding", "")
		fs.StringVar(&by, "authorized-by", a.Operator, "")
		fs.StringVar(&via, "via", "ledger", "")
	})
	if err != nil {
		return err
	}
	cents, err := ParseAmount(amount)
	if err != nil {
		return usageError{"fund: " + err.Error()}
	}
	if cents == 0 {
		return usageError{"fund: the amount must be above zero"}
	}
	if strings.TrimSpace(reason) == "" || strings.TrimSpace(by) == "" {
		return usageError{"fund: --reason and --authorized-by must not be blank"}
	}
	if strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		return usageError{"fund: --key must be printable ASCII without spaces"}
	}
	switch via {
	case "ledger":
		return a.credit(ctx, key, account, cents, reason, by)
	case "ach":
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "reason" || f.Name == "authorized-by" {
				err = usageError{"fund: --" + f.Name + " belongs to the ledger posting and does not apply to --via ach"}
			}
		})
		if err != nil {
			return err
		}
		return a.fundACH(ctx, key, account, cents)
	}
	return usageError{"fund: --via must be ledger or ach"}
}

// credit posts one funding adjustment and prints its transaction.
func (a *app) credit(ctx context.Context, key, account string, cents int64, reason, by string) error {
	ledger, closeLedger, err := a.DialLedger(a.ledgerTarget)
	if err != nil {
		return fmt.Errorf("ledger %s: %w", a.ledgerTarget, err)
	}
	defer func() { _ = closeLedger() }()
	tx, err := fund.Funder{Ledger: ledger, Clock: a.Clock}.Credit(ctx, key, "customer:"+account, cents, reason, by)
	if err != nil {
		return err
	}
	a.printf("transaction_id %s\n", tx.GetId())
	return nil
}

type outcome struct {
	LifecycleID         string `json:"lifecycle_id"`
	ResponseCode        string `json:"response_code"`
	ApprovalCode        string `json:"approval_code"`
	TimedOut            bool   `json:"timed_out"`
	TimeoutReversalCode string `json:"timeout_reversal_code"`
}

// authorize sends one 0100 through network-sim on a fresh key, so every tap is a new purchase.
func (a *app) authorize(ctx context.Context, c card, amountMinor int64, merchant string) (outcome, error) {
	return a.authorizeKeyed(ctx, c, amountMinor, merchant, uuid.NewString())
}

// authorizeKeyed sends one 0100 under key: network-sim stores the reply, so the same key and body answers with the same
// code, approval and lifecycle and places no second hold.
func (a *app) authorizeKeyed(ctx context.Context, c card, amountMinor int64, merchant, key string) (outcome, error) {
	var o outcome
	body := map[string]any{"pan": c.Number, "expiry": c.Expiry, "amount_minor": amountMinor, "merchant_id": merchant}
	err := a.call(ctx, "POST", a.simURL+"/v1/authorizations", "", key, body, &o)
	return o, err
}

// tap takes no --mcc: the merchant decides the category, and network-sim seeds one merchant per category.
func (a *app) tap(ctx context.Context, args []string) error {
	var c card
	var amount, merchant, key string
	if _, err := flags("tap", args, []string{"card", "expiry", "amount"}, func(fs *flag.FlagSet) {
		fs.StringVar(&c.Number, "card", "", "")
		fs.StringVar(&c.Expiry, "expiry", "", "")
		fs.StringVar(&amount, "amount", "", "")
		fs.StringVar(&merchant, "merchant", defaultMerchant, "")
		fs.StringVar(&key, "key", "", "")
	}); err != nil {
		return err
	}
	cents, err := ParseAmount(amount)
	if err != nil {
		return usageError{"tap: " + err.Error()}
	}
	if key == "" {
		key = uuid.NewString()
	}
	o, err := a.authorizeKeyed(ctx, c, cents, merchant, key)
	if err != nil {
		return err
	}
	a.printf("response_code %s\napproval_code %s\nlifecycle_id %s\n", o.ResponseCode, o.ApprovalCode, o.LifecycleID)
	if o.TimedOut {
		a.printf("timed_out true\ntimeout_reversal_code %s\n", o.TimeoutReversalCode)
	}
	return nil
}

func (a *app) status(ctx context.Context, args []string) error {
	var account string
	if _, err := flags("status", args, []string{"account"}, func(fs *flag.FlagSet) { fs.StringVar(&account, "account", "", "") }); err != nil {
		return err
	}
	bearer, err := a.loadSession()
	if err != nil {
		return err
	}
	return a.printStatus(ctx, bearer, account)
}

func (a *app) printStatus(ctx context.Context, bearer, account string) error {
	base := a.accountsURL + "/v1/accounts/" + url.PathEscape(account)
	var bal struct {
		Posted    int64 `json:"posted_minor"`
		Held      int64 `json:"held_minor"`
		Available int64 `json:"available_minor"`
		Overdrawn bool  `json:"overdrawn"`
	}
	if err := a.call(ctx, "GET", base, bearer, "", nil, &bal); err != nil {
		return err
	}
	var act struct {
		Holds []struct {
			LifecycleID string `json:"lifecycle_id"`
			HeldMinor   int64  `json:"held_minor"`
		} `json:"holds"`
	}
	if err := a.call(ctx, "GET", base+"/transactions", bearer, "", nil, &act); err != nil {
		return err
	}
	a.printf("posted %d\nheld %d\navailable %d\nholds %d\n", bal.Posted, bal.Held, bal.Available, len(act.Holds))
	if bal.Overdrawn {
		a.printf("overdrawn true\n")
	}
	for _, h := range act.Holds {
		a.printf("hold %s %d\n", h.LifecycleID, h.HeldMinor)
	}
	return nil
}

func sha256sum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
