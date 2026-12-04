package money_test

import (
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/money"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name     string
		currency string
		wantErr  bool
	}{
		{"usd", "USD", false},
		{"lower case", "usd", true},
		{"too short", "US", true},
		{"too long", "USDC", true},
		{"digit", "US1", true},
		{"empty", "", true},
		{"non-ASCII", "ÜSD", true},
		{"two-letter non-ASCII", "ÜS", true},
		{"lowest letters", "AAA", false},
		{"highest letters", "ZZZ", false},
		{"mixed bounds", "AZN", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := money.New(100, tt.currency)
			if (err != nil) != tt.wantErr {
				t.Fatalf("New(100, %q) error = %v, wantErr %v", tt.currency, err, tt.wantErr)
			}
			if err == nil && (got.Minor != 100 || got.Currency != tt.currency) {
				t.Fatalf("New(100, %q) = %+v", tt.currency, got)
			}
		})
	}
}

func mustNew(t testing.TB, minor int64, currency string) money.Amount {
	t.Helper()
	a, err := money.New(minor, currency)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAddSub(t *testing.T) {
	tests := []struct {
		name    string
		op      string
		a, b    int64
		curB    string
		want    int64
		wantErr error
	}{
		{"add", "add", 1250, 350, "USD", 1600, nil},
		{"add zero", "add", 0, 0, "USD", 0, nil},
		{"add negative", "add", 100, -300, "USD", -200, nil},
		{"add reaches max", "add", math.MaxInt64 - 1, 1, "USD", math.MaxInt64, nil},
		{"add reaches min", "add", math.MinInt64 + 1, -1, "USD", math.MinInt64, nil},
		{"add overflows max", "add", math.MaxInt64, 1, "USD", 0, money.ErrOverflow},
		{"add overflows min", "add", math.MinInt64, -1, "USD", 0, money.ErrOverflow},
		{"add min and max", "add", math.MinInt64, math.MaxInt64, "USD", -1, nil},
		{"add currency mismatch", "add", 1, 1, "EUR", 0, money.ErrCurrencyMismatch},
		{"sub", "sub", 1250, 350, "USD", 900, nil},
		{"sub below zero", "sub", 100, 300, "USD", -200, nil},
		{"sub reaches max", "sub", math.MaxInt64 - 1, -1, "USD", math.MaxInt64, nil},
		{"sub reaches min", "sub", math.MinInt64 + 1, 1, "USD", math.MinInt64, nil},
		{"sub overflows min", "sub", math.MinInt64, 1, "USD", 0, money.ErrOverflow},
		{"sub overflows max", "sub", math.MaxInt64, -1, "USD", 0, money.ErrOverflow},
		{"sub negated min", "sub", 0, math.MinInt64, "USD", 0, money.ErrOverflow},
		{"sub currency mismatch", "sub", 1, 1, "EUR", 0, money.ErrCurrencyMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := mustNew(t, tt.a, "USD"), mustNew(t, tt.b, tt.curB)
			var got money.Amount
			var err error
			if tt.op == "add" {
				got, err = a.Add(b)
			} else {
				got, err = a.Sub(b)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err == nil && (got.Minor != tt.want || got.Currency != "USD") {
				t.Fatalf("got %+v, want %d USD", got, tt.want)
			}
		})
	}
}

func FuzzAddSub(f *testing.F) {
	f.Add(int64(0), int64(0))
	f.Add(int64(1250), int64(350))
	f.Add(int64(math.MaxInt64), int64(1))
	f.Add(int64(math.MinInt64), int64(-1))
	f.Add(int64(math.MinInt64), int64(math.MaxInt64))
	f.Add(int64(math.MaxInt64), int64(math.MinInt64))
	f.Add(int64(math.MinInt64+1), int64(-1))
	f.Add(int64(math.MaxInt64-1), int64(1))
	f.Fuzz(func(t *testing.T, x, y int64) {
		a, b := mustNew(t, x, "USD"), mustNew(t, y, "USD")
		sum, err := a.Add(b)
		exact := new(big.Int).Add(big.NewInt(x), big.NewInt(y))
		if fits := exact.IsInt64(); fits == errors.Is(err, money.ErrOverflow) {
			t.Fatalf("Add(%d, %d) error = %v, but exact sum %v fits int64 = %v", x, y, err, exact, fits)
		}
		if err != nil {
			return
		}
		back, err := sum.Sub(b)
		if err != nil {
			t.Fatalf("Sub after Add(%d, %d) failed: %v", x, y, err)
		}
		if back != a {
			t.Fatalf("(%d + %d) - %d = %d", x, y, y, back.Minor)
		}
	})
}
