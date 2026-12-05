package contracts_test

import (
	"maps"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
)

// Reason numbers are wire values shared by every service.
func TestReason_NumbersUnchanged(t *testing.T) {
	want := map[string]int32{
		"REASON_UNSPECIFIED":            0,
		"REASON_INSUFFICIENT_FUNDS":     1,
		"REASON_CARD_NOT_FOUND":         2,
		"REASON_CARD_INACTIVE":          3,
		"REASON_CARD_EXPIRED":           4,
		"REASON_CURRENCY_NOT_SUPPORTED": 5,
		"REASON_MCC_BLOCKED":            6,
		"REASON_LIMIT_EXCEEDED":         7,
		"REASON_HOLD_NOT_FOUND":         8,
		"REASON_HOLD_NOT_ACTIVE":        9,
		"REASON_UNBALANCED":             10,
		"REASON_ACCOUNT_NOT_FOUND":      11,
		"REASON_LIFECYCLE_REVERSED":     12,
		"REASON_INVALID_POSTING":        13,
		"REASON_MERCHANT_NOT_ALLOWED":   14,
		"REASON_SPENDER_EXPIRED":        15,
	}
	if got := commonv1.Reason_value; !maps.Equal(got, want) {
		t.Fatalf("Reason values changed:\n got: %v\nwant: %v", got, want)
	}
}

func TestMoney_FieldNumbersUnchanged(t *testing.T) {
	fields := (&commonv1.Money{}).ProtoReflect().Descriptor().Fields()
	if fields.Len() != 2 {
		t.Fatalf("Money has %d fields, want 2", fields.Len())
	}
	for _, want := range []struct {
		name string
		num  protoreflect.FieldNumber
		kind protoreflect.Kind
	}{
		{"amount_minor", 1, protoreflect.Int64Kind},
		{"currency", 2, protoreflect.StringKind},
	} {
		f := fields.ByName(protoreflect.Name(want.name))
		if f == nil {
			t.Fatalf("Money has no field %q", want.name)
		}
		if f.Number() != want.num || f.Kind() != want.kind {
			t.Errorf("Money.%s = number %d kind %v, want number %d kind %v", want.name, f.Number(), f.Kind(), want.num, want.kind)
		}
	}
}
