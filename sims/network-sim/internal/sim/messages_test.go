package sim

import (
	"bytes"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

func TestAuthMessage_CarriesTheStoredBusinessDate_ByteForByte(t *testing.T) {
	a := db.Authorization{
		LifecycleID: "000000000000001", Pan: "9999420000000012", Expiry: "2912", MerchantID: "SIMCOFFEE000001", AmountMinor: 450, Currency: "840",
		AuthType: "FIN", AcquirerID: "100001", Stan: "000001", TransmittedAt: "1205103015", BusinessDate: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}
	m := db.Merchant{MerchantID: "SIMCOFFEE000001", Name: "CORNER COFFEE SF", Mcc: "5814"}
	first, err := authMessage(a, m)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := first.GetString(15); v != "1205" {
		t.Errorf("DE15 = %q, want 1205", v)
	}
	// A retransmission is built from the same row later, when the open date has moved on: it must not change.
	again, err := authMessage(a, m)
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := first.Pack()
	b2, _ := again.Pack()
	if !bytes.Equal(b1, b2) {
		t.Errorf("a retransmission differs from the first send:\n%s\n%s", b1, b2)
	}
}
