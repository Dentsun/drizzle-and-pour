// Package iso8583 holds the Drizzle message profile on top of the 1987 ASCII spec
// from moov-io/iso8583: the spec, pack and unpack checks, field helpers, the
// two-byte length framing and a client and server on moov-io/iso8583-connection.
// A packed message carries no length header; framing adds it.
package iso8583

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	moov "github.com/moov-io/iso8583"
	"github.com/moov-io/iso8583/encoding"
	"github.com/moov-io/iso8583/field"
	"github.com/moov-io/iso8583/padding"
	"github.com/moov-io/iso8583/prefix"
)

// knownMTIs are the types the profile can carry.
var knownMTIs = []string{"0100", "0110", "0400", "0410", "0800", "0810"}

// numericContent are the fixed or LL string fields whose content must be digits.
// moov's Numeric would check this but drops leading zeros on read.
var numericContent = []int{2, 3, 7, 11, 14, 15, 18, 22, 32, 39, 49, 70, 90, 95}

var spec = buildSpec()

// Spec returns the Drizzle profile. It reuses the MTI and bitmap definitions of
// moov's Spec87 and defines the data elements Drizzle uses. The spec is read-only
// (moov builds each message's fields as copies), so it is shared.
func Spec() *moov.MessageSpec { return spec }

func buildSpec() *moov.MessageSpec {
	return &moov.MessageSpec{
		Name: "Drizzle ISO 8583 profile",
		Fields: map[int]field.Field{
			0: moov.Spec87.Fields[0],
			1: moov.Spec87.Fields[1],
			2: field.NewString(&field.Spec{Length: 19, Description: "Card number", Enc: encoding.ASCII, Pref: prefix.ASCII.LL}),
			3: fixed(6, "Processing code"),
			// Numeric: the amount is an integer. GetString returns it without leading zeros and Pack pads it back to 12.
			4:  amount(),
			7:  fixed(10, "Transmission date and time, MMDDhhmmss"),
			11: fixed(6, "Trace number (STAN)"),
			14: fixed(4, "Expiry, YYMM"),
			15: fixed(4, "Business date, MMDD"),
			18: fixed(4, "Merchant category code"),
			22: fixed(3, "Entry mode"),
			32: field.NewString(&field.Spec{Length: 11, Description: "Acquirer ID", Enc: encoding.ASCII, Pref: prefix.ASCII.LL}),
			37: fixedChars(12, "Retrieval reference"),
			38: fixedChars(6, "Approval code"),
			39: fixed(2, "Response code"),
			41: fixedChars(8, "Terminal ID"),
			42: fixedChars(15, "Merchant ID"),
			43: fixedChars(40, "Merchant name and location"),
			48: field.NewString(&field.Spec{Length: 999, Description: "Additional data: authorization type", Enc: encoding.ASCII, Pref: prefix.ASCII.LLL}),
			49: fixed(3, "Currency"),
			55: field.NewString(&field.Spec{Length: 999, Description: "Chip data, accepted and ignored", Enc: encoding.ASCII, Pref: prefix.ASCII.LLL}),
			62: field.NewString(&field.Spec{Length: 999, Description: "Private data: lifecycle ID", Enc: encoding.ASCII, Pref: prefix.ASCII.LLL}),
			70: fixed(3, "Network code: 001 sign-on, 301 echo"),
			90: fixed(42, "Original data elements"),
			95: fixed(42, "Replacement amount: new total, then zero fill"),
		},
	}
}

// Unpack parses a packed message with the Drizzle profile. Beyond moov's checks it
// rejects unknown MTIs, trailing bytes, non-digit content in numeric fields and a
// negative amount. It does not check that required elements such as DE2 and DE4
// are present; the caller must. The error carries the message text only: moov's
// UnpackError holds the raw message, including the PAN.
func Unpack(raw []byte) (*moov.Message, error) {
	msg := moov.NewMessage(Spec())
	if err := msg.Unpack(raw); err != nil {
		return nil, plain(err)
	}
	mti, err := msg.GetMTI()
	if err != nil {
		return nil, plain(err)
	}
	if !slices.Contains(knownMTIs, mti) {
		return nil, fmt.Errorf("unknown MTI %q", mti)
	}
	for _, de := range numericContent {
		v, err := msg.GetString(de)
		if err != nil {
			return nil, plain(err)
		}
		if strings.Trim(v, "0123456789") != "" {
			return nil, fmt.Errorf("DE%d is not all digits", de)
		}
	}
	if _, err := LifecycleID(msg); err != nil {
		return nil, err
	}
	amt, err := msg.GetString(4)
	if err != nil {
		return nil, plain(err)
	}
	if strings.HasPrefix(amt, "-") {
		return nil, errors.New("DE4 is negative")
	}
	// moov reports no consumed length, so trailing bytes show up as a repack mismatch.
	repacked, err := msg.Pack()
	if err != nil {
		return nil, plain(err)
	}
	if !bytes.Equal(repacked, raw) {
		return nil, errors.New("message has trailing bytes or a non-canonical field encoding")
	}
	return msg, nil
}

// fixed is a fixed-length string. moov's Numeric drops leading zeros on read, which
// would corrupt MMDDhhmmss, STAN and processing code, so Unpack checks the digits.
func fixed(length int, desc string) field.Field {
	return field.NewString(&field.Spec{
		Length: length, Description: desc, Enc: encoding.ASCII, Pref: prefix.ASCII.Fixed,
	})
}

func fixedChars(length int, desc string) field.Field {
	return field.NewString(&field.Spec{
		Length: length, Description: desc, Enc: encoding.ASCII,
		Pref: prefix.ASCII.Fixed, Pad: padding.Right(' '),
	})
}

func amount() field.Field {
	return field.NewNumeric(&field.Spec{
		Length: 12, Description: "Amount, minor units", Enc: encoding.ASCII,
		Pref: prefix.ASCII.Fixed, Pad: padding.Left('0'),
	})
}

// plain drops the wrapped moov error so no raw message travels with it.
func plain(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(err.Error())
}
