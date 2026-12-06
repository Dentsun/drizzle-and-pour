package cli

import (
	"math"
	"testing"
)

func TestParseAmount_Cents(t *testing.T) {
	if got, err := ParseAmount("1.005"); err == nil {
		t.Errorf("ParseAmount(%q) = %d; want a refusal, a third decimal is not a cent", "1.005", got)
	}
	for _, tt := range []struct {
		in   string
		want int64
	}{
		{"100.00", 10000},
		{"4.5", 450},
		{"4.50", 450},
		{"100", 10000},
		{"0.01", 1},
		{"0", 0},
		{"92233720368547758.07", math.MaxInt64},
	} {
		got, err := ParseAmount(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("ParseAmount(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
		}
	}
}

func TestParseAmount_Cents_Refuses(t *testing.T) {
	for _, in := range []string{
		"1.005", "", " ", "-1", "+1", "1.", ".5", "1.2.3", "1e3", "abc", "1,000.00", " 4.50", "4.50 ", "$4.50",
		"92233720368547758.08", "99999999999999999999",
	} {
		if got, err := ParseAmount(in); err == nil {
			t.Errorf("ParseAmount(%q) = %d; want a refusal", in, got)
		}
	}
}
