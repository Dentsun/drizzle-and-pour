package scanner_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/scanner"
)

func TestClassify_ByRecipientThenSender(t *testing.T) {
	treasury := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	depositAddr := common.HexToAddress("0x00000000000000000000000000000000000000d1")
	stranger := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	zero := common.Address{}
	defaults := []common.Address{zero}
	replaced := []common.Address{stranger}
	for _, c := range []struct {
		name               string
		to, from           common.Address
		toDeposit, fromDep bool
		capital            []common.Address
		kind               string
		ok                 bool
	}{
		{"to a deposit address from a capital source", depositAddr, zero, true, false, defaults, "deposit", true},
		{"to a deposit address from anyone", depositAddr, stranger, true, false, defaults, "deposit", true},
		{"to treasury from a deposit address", treasury, depositAddr, false, true, defaults, "sweep", true},
		{"to treasury from 0x0 with default sources", treasury, zero, false, false, defaults, "capital", true},
		{"to treasury from 0x0 when the sources replace the default", treasury, zero, false, false, replaced, "suspense_in", true},
		{"to treasury from a replaced source", treasury, stranger, false, false, replaced, "capital", true},
		{"to treasury from anyone else", treasury, stranger, false, false, defaults, "suspense_in", true},
		{"to an unrelated recipient", stranger, zero, false, false, defaults, "", false},
	} {
		kind, ok := scanner.Classify(c.to, c.from, treasury, c.toDeposit, c.fromDep, c.capital, common.Address{})
		if kind != c.kind || ok != c.ok {
			t.Errorf("%s: got %q, %v; want %q, %v", c.name, kind, ok, c.kind, c.ok)
		}
	}
}

func TestScanner_RampClassify_ProviderBeforeCapital(t *testing.T) {
	treasury := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	provider := common.HexToAddress("0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	zero := common.Address{}
	for _, c := range []struct {
		name               string
		to, from, provider common.Address
		capital            []common.Address
		kind               string
	}{
		{"to treasury from the provider", treasury, provider, provider, []common.Address{zero}, "ramp"},
		{"to treasury from the provider listed as capital", treasury, provider, provider, []common.Address{provider}, "ramp"},
		{"a mint to treasury with the ramp on", treasury, zero, provider, []common.Address{zero}, "capital"},
		{"a mint to treasury with the ramp off", treasury, zero, zero, []common.Address{zero}, "capital"},
		{"from the provider to someone else", provider, provider, provider, []common.Address{zero}, ""},
	} {
		kind, _ := scanner.Classify(c.to, c.from, treasury, false, false, c.capital, c.provider)
		if kind != c.kind {
			t.Errorf("%s: got %q, want %q", c.name, kind, c.kind)
		}
	}
}
