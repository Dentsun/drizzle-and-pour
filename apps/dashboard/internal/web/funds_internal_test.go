package web

import "testing"

func TestParseCents(t *testing.T) {
	for in, want := range map[string]int64{
		"25": 2500, "25.5": 2550, "25.50": 2550, "0.01": 1, " $1,0 ": -1, "$7.05": 705, "1000000": 100000000, "1000000.00": 100000000,
		"": -1, "0": -1, "0.00": -1, "-5": -1, "+5": -1, "1.234": -1, "12.": -1, ".5": -1, "1e3": -1, "1000000.01": -1,
		"99999999999999999999": -1, "１２": -1,
	} {
		got, ok := parseCents(in)
		if want < 0 {
			if ok {
				t.Errorf("parseCents(%q) = %d, want it refused", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("parseCents(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
}
