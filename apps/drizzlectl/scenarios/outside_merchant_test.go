package scenarios

import (
	"strings"
	"testing"
)

func TestOutsideShopKey_PicksTheShopEntry(t *testing.T) {
	got, err := OutsideShopKey("SIMOTHER0000001=aaaa, SHOP30000000001=bbbb")
	if err != nil || got != "bbbb" {
		t.Fatalf("got %q, %v; want the SHOP30000000001 entry", got, err)
	}
}

func TestOutsideShopKey_MissingEntryIsAnErrorThatShowsNoKey(t *testing.T) {
	for _, in := range []string{"", "SIMOTHER0000001=aaaa", "SHOP30000000001="} {
		got, err := OutsideShopKey(in)
		if err == nil {
			t.Errorf("OutsideShopKey(%q) = %q, want an error", in, got)
			continue
		}
		if strings.Contains(err.Error(), "aaaa") || !strings.Contains(err.Error(), MerchantKeysEnv) {
			t.Errorf("OutsideShopKey(%q) error %q, want it to name %s and show no key", in, err, MerchantKeysEnv)
		}
	}
}
