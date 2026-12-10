package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

// request is a parsed 0100 or 0400. It holds the card's hash, never the number: nothing here may log or return DE2.
type request struct {
	key          string // the dedupe key
	kind         string
	lifecycle    string
	stan         string
	amount       int64
	procCode     string
	currency     string
	mcc          string
	expiry       string
	merchantID   string
	merchantName string
	panHash      []byte
	newTotal     int64 // DE95 of a reversal
	hasNewTotal  bool
	// businessDate is DE15's date at midnight UTC; the zero time means the message carried none.
	businessDate time.Time
}

// field returns a data element and whether the message carries it with a value.
func field(msg *moov.Message, de int) (string, bool) {
	if msg.GetField(de) == nil {
		return "", false
	}
	v, err := msg.GetString(de)
	return v, err == nil && v != ""
}

func missing(msg *moov.Message, des ...int) error {
	for _, de := range des {
		if _, ok := field(msg, de); !ok {
			return fmt.Errorf("DE%d is missing", de)
		}
	}
	return nil
}

// currencyOf maps DE49 to the ISO 4217 code policy and the ledger use. Only 840 is USD; any other value is passed on
// as it is, so policy declines it.
func currencyOf(de49 string) string {
	if de49 == "840" {
		return "USD"
	}
	return de49
}

// parseAuth reads a 0100. Its errors name a data element and never carry a value, so they are safe to log. reference is
// the business date DE15's year is read against (ADR 0059): card-auth has only the wall clock, so the caller passes that.
// shortcut: a simulated business date more than about six months from real time picks the wrong year; upgrade when the
// network sends a date that carries a year.
func parseAuth(msg *moov.Message, panKey []byte, reference time.Time) (*request, error) {
	if err := missing(msg, 2, 3, 4, 7, 11, 14, 18, 32, 42, 49, 62); err != nil {
		return nil, err
	}
	de48, _ := field(msg, 48)
	kind, ok := authKind(de48)
	if !ok {
		return nil, errors.New("DE48 is not FIN, EST or INC")
	}
	amount, err := amountOf(msg)
	if err != nil {
		return nil, err
	}
	lifecycle, err := iso8583.LifecycleID(msg)
	if err != nil {
		return nil, err
	}
	merchant, err := iso8583.MerchantID(msg)
	if err != nil {
		return nil, err
	}
	businessDate, _, err := iso8583.BusinessDate(msg, reference)
	if err != nil {
		return nil, err
	}
	number, _ := field(msg, 2)
	r := &request{
		businessDate: businessDate, kind: kind, lifecycle: lifecycle, amount: amount, merchantID: merchant, panHash: pan.Hash(panKey, number),
	}
	r.procCode, _ = field(msg, 3)
	r.stan, _ = field(msg, 11)
	r.mcc, _ = field(msg, 18)
	r.expiry, _ = field(msg, 14)
	de49, _ := field(msg, 49)
	r.currency = currencyOf(de49)
	name, _ := field(msg, 43)
	r.merchantName = strings.TrimSpace(name)
	r.key = dedupeKey("auth", msg)
	return r, nil
}

// parseReversal reads a 0400. DE90 is checked for shape and not used further in v1: the lifecycle in DE62 finds the
// holds, so the original message is not matched.
func parseReversal(msg *moov.Message) (*request, error) {
	if err := missing(msg, 7, 11, 32, 62, 90); err != nil {
		return nil, err
	}
	de90, _ := field(msg, 90)
	if _, err := iso8583.ParseOriginalData(de90); err != nil {
		return nil, err
	}
	lifecycle, err := iso8583.LifecycleID(msg)
	if err != nil {
		return nil, err
	}
	newTotal, has, err := iso8583.NewTotal(msg)
	if err != nil {
		return nil, err
	}
	r := &request{kind: kindReversal, lifecycle: lifecycle, newTotal: newTotal, hasNewTotal: has, key: dedupeKey("rev", msg)}
	r.stan, _ = field(msg, 11)
	r.mcc, _ = field(msg, 18)
	merchant, err := iso8583.MerchantID(msg)
	if err != nil {
		return nil, err
	}
	r.merchantID = merchant
	name, _ := field(msg, 43)
	r.merchantName = strings.TrimSpace(name)
	if de49, ok := field(msg, 49); ok {
		r.currency = currencyOf(de49)
	} else {
		r.currency = "USD"
	}
	return r, nil
}

// dedupeKey is prefix|DE32|DE11|DE7, the same identity the reply matching in platform/iso8583 uses.
func dedupeKey(prefix string, msg *moov.Message) string {
	acquirer, _ := field(msg, 32)
	stan, _ := field(msg, 11)
	t, _ := field(msg, 7)
	return prefix + "|" + acquirer + "|" + stan + "|" + t
}

func amountOf(msg *moov.Message) (int64, error) {
	v, err := msg.GetString(4)
	if err != nil {
		return 0, errors.New("DE4 is unreadable")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("DE4 is not an amount")
	}
	return n, nil
}
