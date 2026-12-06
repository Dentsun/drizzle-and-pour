package harness

import "testing"

func TestShopKeyFrom_PicksTheShopEntry(t *testing.T) {
	got, err := shopKeyFrom("SIMOTHER0000001=aaaa, SHOP30000000001=bbbb")
	if err != nil || got != "bbbb" {
		t.Fatalf("got %q, %v; want the SHOP30000000001 entry", got, err)
	}
}

func TestShopKeyFrom_MissingEntryIsAnError(t *testing.T) {
	for _, in := range []string{"", "SIMOTHER0000001=aaaa", "SHOP30000000001="} {
		if got, err := shopKeyFrom(in); err == nil {
			t.Errorf("shopKeyFrom(%q) = %q, want an error", in, got)
		}
	}
}
