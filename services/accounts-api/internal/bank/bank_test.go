package bank

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

var secret = []byte("webhook-secret-for-tests")

func TestVerify_AcceptsOnlyTheBodysSignature(t *testing.T) {
	body := []byte(`{"type":"deposit"}`)
	good := Sign(secret, body)
	cases := map[string]struct {
		secret []byte
		body   string
		header string
		want   bool
	}{
		"signed":             {secret, string(body), good, true},
		"missing header":     {secret, string(body), "", false},
		"no prefix":          {secret, string(body), strings.TrimPrefix(good, "sha256="), false},
		"uppercase hex":      {secret, string(body), "sha256=" + strings.ToUpper(strings.TrimPrefix(good, "sha256=")), false},
		"other body":         {secret, `{"type":"return"}`, good, false},
		"other secret":       {[]byte("another-secret-for-tests"), string(body), good, false},
		"empty secret signs": {nil, string(body), Sign(nil, body), false},
	}
	for name, c := range cases {
		if got := Verify(c.secret, []byte(c.body), c.header); got != c.want {
			t.Errorf("%s: Verify = %v, want %v", name, got, c.want)
		}
	}
}

func TestParse_DepositAndReturn(t *testing.T) {
	account := uuid.MustParse("0190a1b2-c3d4-7e5f-8a6b-000000000001")
	d, err := Parse([]byte(`{"type":"deposit","bank_transfer_id":"bt_1","account_id":"` + account.String() + `","amount_minor":10000}`))
	if err != nil {
		t.Fatal(err)
	}
	if d != (Message{Kind: KindDeposit, ID: "bt_1", AccountID: account, AmountMinor: 10000}) || d.LedgerKey() != "ach:bt_1" {
		t.Fatalf("deposit = %+v, key %s", d, d.LedgerKey())
	}
	r, err := Parse([]byte(`{"type":"return","return_id":"ret_1","return_of":"bt_1","amount_minor":10000}`))
	if err != nil {
		t.Fatal(err)
	}
	if r != (Message{Kind: KindReturn, ID: "ret_1", ReturnOf: "bt_1", AmountMinor: 10000}) || r.LedgerKey() != "achr:ret_1" {
		t.Fatalf("return = %+v, key %s", r, r.LedgerKey())
	}
}

func TestParse_RefusesMalformed(t *testing.T) {
	id := `"bt_1"`
	acct := `"0190a1b2-c3d4-7e5f-8a6b-000000000001"`
	cases := map[string]string{
		"not json":                   `deposit`,
		"unknown type":               `{"type":"wire","bank_transfer_id":` + id + `,"account_id":` + acct + `,"amount_minor":1}`,
		"unknown field":              `{"type":"deposit","bank_transfer_id":` + id + `,"account_id":` + acct + `,"amount_minor":1,"memo":"x"}`,
		"trailing data":              `{"type":"deposit","bank_transfer_id":` + id + `,"account_id":` + acct + `,"amount_minor":1} {}`,
		"zero amount":                `{"type":"deposit","bank_transfer_id":` + id + `,"account_id":` + acct + `,"amount_minor":0}`,
		"negative amount":            `{"type":"return","return_id":"r","return_of":"bt_1","amount_minor":-5}`,
		"missing account":            `{"type":"deposit","bank_transfer_id":` + id + `,"amount_minor":1}`,
		"bad account":                `{"type":"deposit","bank_transfer_id":` + id + `,"account_id":"nope","amount_minor":1}`,
		"empty id":                   `{"type":"deposit","bank_transfer_id":"","account_id":` + acct + `,"amount_minor":1}`,
		"nul in id":                  `{"type":"deposit","bank_transfer_id":"bt\u0000","account_id":` + acct + `,"amount_minor":1}`,
		"space in id":                `{"type":"deposit","bank_transfer_id":"bt 1","account_id":` + acct + `,"amount_minor":1}`,
		"missing return_of":          `{"type":"return","return_id":"r","amount_minor":1}`,
		"deposit fields on a return": `{"type":"return","return_id":"r","return_of":"bt_1","account_id":` + acct + `,"amount_minor":1}`,
		// The ledger caps a key at 256 bytes, so "achr:" leaves 251 for the ID.
		"ledger key too long": `{"type":"return","return_id":"` + strings.Repeat("r", 252) + `","return_of":"bt_1","amount_minor":1}`,
	}
	for name, body := range cases {
		if m, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: parsed as %+v, want an error", name, m)
		}
	}
	longest := `{"type":"return","return_id":"` + strings.Repeat("r", 251) + `","return_of":"bt_1","amount_minor":1}`
	if _, err := Parse([]byte(longest)); err != nil {
		t.Errorf("a 251-byte return ID: %v, want it accepted", err)
	}
}
