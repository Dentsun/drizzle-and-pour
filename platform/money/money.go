// Package money holds amounts as int64 minor units with an ISO 4217 currency code. There are no floats.
package money

import (
	"errors"
	"fmt"
	"math"
)

var (
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	ErrOverflow         = errors.New("money: int64 overflow")
	ErrInvalidCurrency  = errors.New("money: currency must be three upper-case letters")
)

// Amount is a signed number of minor units (cents for USD) in one currency.
type Amount struct {
	Minor    int64
	Currency string
}

// New returns an Amount, rejecting anything that is not three upper-case ASCII letters.
func New(minor int64, currency string) (Amount, error) {
	if len(currency) != 3 {
		return Amount{}, fmt.Errorf("%w: %q", ErrInvalidCurrency, currency)
	}
	for i := range len(currency) {
		if c := currency[i]; c < 'A' || c > 'Z' {
			return Amount{}, fmt.Errorf("%w: %q", ErrInvalidCurrency, currency)
		}
	}
	return Amount{Minor: minor, Currency: currency}, nil
}

// Add returns a+b, or ErrCurrencyMismatch or ErrOverflow.
func (a Amount) Add(b Amount) (Amount, error) {
	if a.Currency != b.Currency {
		return Amount{}, ErrCurrencyMismatch
	}
	if (b.Minor > 0 && a.Minor > math.MaxInt64-b.Minor) || (b.Minor < 0 && a.Minor < math.MinInt64-b.Minor) {
		return Amount{}, ErrOverflow
	}
	return Amount{Minor: a.Minor + b.Minor, Currency: a.Currency}, nil
}

// Sub returns a-b, or ErrCurrencyMismatch or ErrOverflow.
func (a Amount) Sub(b Amount) (Amount, error) {
	if a.Currency != b.Currency {
		return Amount{}, ErrCurrencyMismatch
	}
	if (b.Minor > 0 && a.Minor < math.MinInt64+b.Minor) || (b.Minor < 0 && a.Minor > math.MaxInt64+b.Minor) {
		return Amount{}, ErrOverflow
	}
	return Amount{Minor: a.Minor - b.Minor, Currency: a.Currency}, nil
}
