package iso8583

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	moov "github.com/moov-io/iso8583"
	moverrors "github.com/moov-io/iso8583/errors"
)

// maxAmount is the largest value DE4 and DE95 can carry: 12 digits.
const maxAmount = 999_999_999_999

// replyMTI maps each request type to its reply.
var replyMTI = map[string]string{"0100": "0110", "0400": "0410", "0800": "0810"}

// echoed are the data elements a reply copies from its request when present. DE70
// is included so a sign-on or echo reply says which one it answers.
var echoed = []int{2, 3, 4, 7, 11, 32, 37, 41, 49, 62, 70}

// Pack packs msg and checks that Unpack would accept the result, so a sender
// never emits a message the profile refuses. Errors are *moverrors.PackError so
// the connection library skips the message instead of closing the connection.
func Pack(msg *moov.Message) ([]byte, error) {
	packed, err := msg.Pack()
	if err != nil {
		return nil, &moverrors.PackError{Err: plain(err)}
	}
	if _, err := Unpack(packed); err != nil {
		return nil, &moverrors.PackError{Err: err}
	}
	return packed, nil
}

// LifecycleID returns DE62, or "" when it is absent. It must be 15 digits.
func LifecycleID(msg *moov.Message) (string, error) {
	id, err := msg.GetString(62)
	if err != nil {
		return "", plain(err)
	}
	if id != "" && !allDigits(id, 15) {
		return "", errors.New("DE62 is not a 15-digit lifecycle ID")
	}
	return id, nil
}

// SetLifecycleID sets DE62 to a 15-digit lifecycle ID.
func SetLifecycleID(msg *moov.Message, id string) error {
	if !allDigits(id, 15) {
		return errors.New("lifecycle ID must be 15 digits")
	}
	return msg.Field(62, id)
}

// SetBusinessDate sets DE15 to the MMDD of t's UTC date: the business date network-sim is on.
func SetBusinessDate(msg *moov.Message, t time.Time) error {
	return msg.Field(15, t.UTC().Format("0102"))
}

// BusinessDate returns the date DE15 names, at midnight UTC, and whether the message has one. DE15 carries no year, so
// the year is the candidate nearest now. shortcut: that picks the right year only while the date is within half a year
// of the real clock, which a demo that closes a few days at a time stays inside; carry a year if a run needs more.
func BusinessDate(msg *moov.Message, now time.Time) (time.Time, bool, error) {
	if msg.GetField(15) == nil {
		return time.Time{}, false, nil
	}
	v, err := msg.GetString(15)
	if err != nil {
		return time.Time{}, false, plain(err)
	}
	if v == "" {
		return time.Time{}, false, nil
	}
	if !allDigits(v, 4) {
		return time.Time{}, false, errors.New("DE15 is not 4 digits")
	}
	month, _ := strconv.Atoi(v[:2])
	day, _ := strconv.Atoi(v[2:])
	now = now.UTC()
	var best time.Time
	for year := now.Year() - 1; year <= now.Year()+1; year++ {
		c := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		if c.Day() != day || int(c.Month()) != month { // 31 April, 29 February of a common year
			continue
		}
		if best.IsZero() || absDuration(c.Sub(now)) < absDuration(best.Sub(now)) {
			best = c
		}
	}
	if best.IsZero() {
		return time.Time{}, false, errors.New("DE15 is not a date")
	}
	return best, true, nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// MerchantID returns DE42 without its padding. The allowed-merchants list and the
// acquirer API compare it trimmed (ADR 0030).
func MerchantID(msg *moov.Message) (string, error) {
	id, err := msg.GetString(42)
	return strings.TrimSpace(id), plain(err)
}

// SameMerchant compares two merchant IDs ignoring surrounding spaces.
func SameMerchant(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }

// SetNewTotal sets DE95 of a partial reversal: the new total as 12 digits of minor
// units, then 30 zeros for the replacement settlement amount and fees ISO 8583 puts there.
func SetNewTotal(msg *moov.Message, minor int64) error {
	if minor < 0 || minor > maxAmount {
		return fmt.Errorf("new total %d is outside 0..%d", minor, int64(maxAmount))
	}
	return msg.Field(95, fmt.Sprintf("%012d%030d", minor, 0))
}

// NewTotal returns the new total in DE95 and whether the message has one. A
// reversal without DE95 is a full reversal.
func NewTotal(msg *moov.Message) (minor int64, ok bool, err error) {
	if msg.GetField(95) == nil {
		return 0, false, nil
	}
	v, err := msg.GetString(95)
	if err != nil {
		return 0, false, plain(err)
	}
	if !allDigits(v, 42) {
		return 0, false, errors.New("DE95 is not 42 digits")
	}
	minor, err = strconv.ParseInt(v[:12], 10, 64)
	return minor, true, err
}

// Original is what DE90 says about the message a reversal undoes. AcquirerID is
// the 11-digit zero-padded form, so DE32 values that differ only in leading zeros
// are indistinguishable here (an ISO 8583 property, not a Drizzle choice).
type Original struct{ MTI, STAN, Time, AcquirerID string }

// OriginalData builds DE90: MTI, STAN, DE7 time and acquirer ID (DE32, zero-padded
// to 11), then 11 zeros for the forwarding institution, which Drizzle does not use.
func OriginalData(mti, stan, de7, de32 string) (string, error) {
	if !allDigits(mti, 4) || !allDigits(stan, 6) || !allDigits(de7, 10) ||
		len(de32) == 0 || len(de32) > 11 || !allDigits(de32, len(de32)) {
		return "", errors.New("DE90 parts must be digits: MTI 4, STAN 6, time 10, acquirer 1 to 11")
	}
	return mti + stan + de7 + fmt.Sprintf("%011s", de32) + strings.Repeat("0", 11), nil
}

// ParseOriginalData splits a DE90 value.
func ParseOriginalData(de90 string) (Original, error) {
	if !allDigits(de90, 42) {
		return Original{}, errors.New("DE90 is not 42 digits")
	}
	return Original{MTI: de90[:4], STAN: de90[4:10], Time: de90[10:20], AcquirerID: de90[20:31]}, nil
}

// NewReply builds the reply to a 0100, 0400 or 0800: the matching reply MTI, the
// echoed data elements that the request has, and DE39 set to code. The caller adds
// DE38 on an approval.
func NewReply(req *moov.Message, code string) (*moov.Message, error) {
	mti, err := req.GetMTI()
	if err != nil {
		return nil, plain(err)
	}
	rmti, ok := replyMTI[mti]
	if !ok {
		return nil, fmt.Errorf("no reply for MTI %q", mti)
	}
	if !allDigits(code, 2) {
		return nil, errors.New("response code must be 2 digits")
	}
	reply := moov.NewMessage(Spec())
	reply.MTI(rmti)
	for _, de := range echoed {
		if req.GetField(de) == nil {
			continue
		}
		v, err := req.GetString(de)
		if err != nil {
			return nil, plain(err)
		}
		if err := reply.Field(de, v); err != nil {
			return nil, plain(err)
		}
	}
	if err := reply.Field(39, code); err != nil {
		return nil, plain(err)
	}
	return reply, nil
}

func allDigits(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789") == ""
}
