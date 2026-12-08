package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

func entry(code string, d ledgerv1.Direction, minor int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountCode: code, Direction: d, AmountMinor: minor}
}

func TestEffectOn_CreditsAddDebitsSubtractAndOtherAccountsAreIgnored(t *testing.T) {
	const mine = "customer:a"
	tx := &ledgerv1.Transaction{Entries: []*ledgerv1.Entry{
		entry(mine, ledgerv1.Direction_DIRECTION_CREDIT, 100),
		entry(mine, ledgerv1.Direction_DIRECTION_DEBIT, 30),
		entry(mine, ledgerv1.Direction_DIRECTION_UNSPECIFIED, 7),
		entry("customer:b", ledgerv1.Direction_DIRECTION_CREDIT, 999),
	}}
	if got := effectOn(mine, tx); got != 70 {
		t.Fatalf("effect = %d, want 70 (+100 -30, the unspecified and the other account's entries ignored)", got)
	}
}

func TestDecode_RefusesDataAfterTheValue(t *testing.T) {
	for body, wantErr := range map[string]bool{
		`{"email":"a@b.c","password":"xxxxxxxx"}`:         false,
		`{"email":"a@b.c","password":"xxxxxxxx"}` + "\n ": false,
		`{"email":"a@b.c","password":"xxxxxxxx"}}`:        true,
		`{"email":"a@b.c","password":"xxxxxxxx"}]`:        true,
		`{"email":"a@b.c","password":"xxxxxxxx"} {}`:      true,
		`{"email":"a@b.c","password":"xxxxxxxx"} nope`:    true,
	} {
		var v struct{ Email, Password string }
		err := decode(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &v)
		if (err != nil) != wantErr {
			t.Errorf("decode(%q) error = %v, want error: %v", body, err, wantErr)
		}
	}
}

func TestLedgerFailure_ClientGoneIsNotAnErrorLogEntry(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	got := ledgerFailure("op", status.Error(codes.Canceled, "context canceled"))
	if got.status == http.StatusInternalServerError || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a cancelled call gave %d and log %q; a client that left is not a server error", got.status, logs.String())
	}
}

func TestPublicType_TranslatesSubaccountPostings(t *testing.T) {
	for stored, want := range map[string]string{
		"agent_allocate": "subaccount_allocate",
		"agent_return":   "subaccount_return",
		"clearing":       "clearing",
	} {
		for _, usd := range []bool{true, false} {
			if got := publicType(stored, usd); got != want {
				t.Errorf("publicType(%q, usd=%v) = %q, want %q", stored, usd, got, want)
			}
		}
	}
}

func TestPublicType_USDModeNamesNoCryptoPosting(t *testing.T) {
	if got := publicType("deposit_usdc", true); got != "deposit" {
		t.Errorf("usd mode: %q, want deposit", got)
	}
	if got := publicType("deposit_usdc", false); got != "deposit_usdc" {
		t.Errorf("usdc_visible: %q, want deposit_usdc", got)
	}
}
