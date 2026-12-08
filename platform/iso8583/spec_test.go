package iso8583_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"
	moverrors "github.com/moov-io/iso8583/errors"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

const testPAN = "4111111111111111" // synthetic test PAN, never a real card

// authRequest is a realistic 0100 in wire form: DE number to value.
var authRequest = map[int]string{
	2:  testPAN,
	3:  "000000",
	4:  "1250", // 12.50 USD in minor units; GetString drops the wire padding
	7:  "1204153045",
	11: "000123",
	14: "2912",
	18: "5814",
	22: "051",
	32: "00012345",
	37: "334455667788",
	41: "TERM0001",
	42: "MERCHANT0000001",
	43: fmt.Sprintf("%-25s%-13s%s", "CORNER COFFEE", "SAN FRANCISCO", "CA"),
	48: "FIN",
	49: "840",
	62: "000000000012345",
}

// goldenRequest is authRequest with DE41 "TERM01", packed: MTI, bitmap, then each
// field with its length prefix or fixed width and right padding.
const goldenRequest = "0100" + "7224440108E18004" +
	"16" + testPAN + "000000" + "000000001250" + "1204153045" + "000123" + "2912" +
	"5814" + "051" + "08" + "00012345" + "334455667788" + "TERM01  " + "MERCHANT0000001" +
	"CORNER COFFEE            SAN FRANCISCOCA" + "003" + "FIN" + "840" + "015" + "000000000012345"

func maskPAN(pan string) string {
	if len(pan) < 10 {
		return pan
	}
	return pan[:6] + strings.Repeat("*", len(pan)-10) + pan[len(pan)-4:]
}

func buildRequest(t *testing.T) *moov.Message {
	t.Helper()
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0100")
	for de, v := range authRequest {
		if err := msg.Field(de, v); err != nil {
			t.Fatalf("set DE%d: %v", de, err)
		}
	}
	return msg
}

func TestRoundTrip0100(t *testing.T) {
	packed, err := buildRequest(t).Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}

	got, err := iso8583.Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}

	mti, err := got.GetMTI()
	if err != nil {
		t.Fatalf("get MTI: %v", err)
	}
	t.Logf("MTI = %s", mti)
	if mti != "0100" {
		t.Errorf("MTI = %q, want 0100", mti)
	}
	for _, de := range []int{2, 3, 4, 7, 11, 14, 18, 22, 32, 37, 41, 42, 43, 48, 49, 62} {
		v, err := got.GetString(de)
		if err != nil {
			t.Fatalf("get DE%d: %v", de, err)
		}
		shown := v
		if de == 2 {
			shown = maskPAN(v)
		}
		t.Logf("DE%-2d = %q", de, shown)
		if v != authRequest[de] {
			t.Errorf("DE%d = %q, want %q", de, v, authRequest[de])
		}
	}

	lifecycle, _ := got.GetString(62)
	if len(lifecycle) != 15 || strings.Trim(lifecycle, "0123456789") != "" {
		t.Errorf("DE62 = %q, want 15 digits", lifecycle)
	}
}

func TestPackedMessageStartsWithMTIAndHasNoLengthHeader(t *testing.T) {
	packed, err := buildRequest(t).Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if !strings.HasPrefix(string(packed), "0100") {
		t.Errorf("packed message starts %q, want MTI 0100 first", packed[:4])
	}
}

func TestPackedBytesMatchGolden(t *testing.T) {
	msg := buildRequest(t)
	if err := msg.Field(41, "TERM01"); err != nil {
		t.Fatalf("set DE41: %v", err)
	}
	packed, err := msg.Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if string(packed) != goldenRequest {
		t.Errorf("packed bytes differ from golden\n got: %s\nwant: %s", packed, goldenRequest)
	}
	if _, err := iso8583.Unpack([]byte(goldenRequest)); err != nil {
		t.Errorf("golden message does not unpack: %v", err)
	}
}

func TestUnpackAcceptsZeroAmount(t *testing.T) {
	raw := strings.Replace(goldenRequest, "000000001250", "000000000000", 1)
	if _, err := iso8583.Unpack([]byte(raw)); err != nil {
		t.Errorf("zero DE4 rejected: %v", err)
	}
}

func TestUnpackErrorsDoNotLeakThePAN(t *testing.T) {
	raw := strings.Replace(goldenRequest, "000000001250", "00000000125X", 1)
	_, err := iso8583.Unpack([]byte(raw))
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	var ue *moverrors.UnpackError
	if errors.As(err, &ue) || strings.Contains(err.Error(), testPAN) {
		t.Errorf("error exposes moov's UnpackError or the PAN: %v", err)
	}
}

func TestUnpackRejectsMalformedMessages(t *testing.T) {
	valid, err := buildRequest(t).Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}

	swap := func(old, repl string) []byte {
		if !strings.Contains(goldenRequest, old) {
			t.Fatalf("golden message lacks %q", old)
		}
		return []byte(strings.Replace(goldenRequest, old, repl, 1))
	}
	cases := map[string][]byte{
		// bitmap sets DE2, DE3, DE4 and DE4 carries 8 digits instead of 12
		"short DE4":      []byte("0100" + "7000000000000000" + "16" + testPAN + "000000" + "00001250"),
		"truncated":      valid[:len(valid)/2],
		"unknown MTI":    append([]byte("0999"), valid[4:]...),
		"empty":          nil,
		"non-digit DE4":  []byte("0100" + "7000000000000000" + "16" + testPAN + "000000" + "00000000125X"),
		"trailing bytes": []byte(goldenRequest + "XYZ"),
		"negative DE4":   swap("000000001250", "-00000000125"),
		"inner minus":    swap("000000001250", "0000000000-5"),
		"signed DE4":     swap("000000001250", "+00000000125"),
		"letters DE2":    swap("16"+testPAN, "16ABCD"+testPAN[4:]),
		"letters DE3":    swap(testPAN+"000000", testPAN+"ABCDEF"),
		"letters DE7":    swap("1204153045", "12041530AB"),
		"letters DE11":   swap("000123", "00012X"),
		"letters DE14":   swap("2912", "29AB"),
		"letters DE18":   swap("5814", "58AB"),
		"letters DE22":   swap("051", "0A1"),
		"letters DE32":   swap("0800012345", "08000123XY"),
		"letters DE49":   swap("840"+"015", "8U0"+"015"),
		"DE2 too long":   swap("16"+testPAN, "20"+testPAN),
		"DE32 too long":  swap("0800012345", "1200012345"),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := iso8583.Unpack(raw); err == nil {
				t.Error("expected an error, got nil")
			} else {
				t.Logf("rejected: %v", err)
			}
		})
	}
}

func TestPackRejectsOversizedAmount(t *testing.T) {
	msg := buildRequest(t)
	if err := msg.Field(4, "1000000000000"); err != nil { // 13 digits
		t.Fatalf("set DE4: %v", err)
	}
	if _, err := msg.Pack(); err == nil {
		t.Error("expected a pack error for a 13-digit DE4, got nil")
	}
}

func TestUnpackNeverPanicsOnAnyTruncation(t *testing.T) {
	valid, err := buildRequest(t).Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	for n := range len(valid) {
		if _, err := iso8583.Unpack(valid[:n]); err == nil {
			t.Fatalf("prefix of %d bytes unpacked without error", n)
		}
	}
}

func TestIso8583_DE15_RoundTrip(t *testing.T) {
	msg := buildRequest(t)
	if err := msg.Field(15, "1205"); err != nil {
		t.Fatal(err)
	}
	packed, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	got, err := iso8583.Unpack(packed)
	if err != nil {
		t.Fatalf("a 0100 with DE15 does not unpack: %v", err)
	}
	if v, _ := got.GetString(15); v != "1205" {
		t.Errorf("DE15 = %q, want 1205", v)
	}
	date, ok, err := iso8583.BusinessDate(got, time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC))
	if err != nil || !ok || !date.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("BusinessDate = %v, %v, %v, want 2026-12-05", date, ok, err)
	}
	raw := strings.Replace(string(packed), "1205", "12X5", 1)
	if _, err := iso8583.Unpack([]byte(raw)); err == nil {
		t.Error("a DE15 that is not digits was accepted")
	}
}

func TestBusinessDate_AbsentIsNotAnError(t *testing.T) {
	if _, ok, err := iso8583.BusinessDate(buildRequest(t), time.Now()); ok || err != nil {
		t.Errorf("ok = %v, err = %v, want false and nil", ok, err)
	}
}

func TestBusinessDate_ReadsTheYearOfTheReference(t *testing.T) {
	at := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name, de15 string
		now        time.Time
		want       time.Time
	}{
		{"a January reference, DE15 of 12-31, is the previous year", "1231", at(2027, 1, 3), day(2026, 12, 31)},
		{"same year", "1205", at(2026, 12, 6), day(2026, 12, 5)},
		{"new year, date still in the old year", "1231", at(2027, 1, 1), day(2026, 12, 31)},
		{"new year, date already in the new year", "0101", at(2026, 12, 31), day(2027, 1, 1)},
		{"leap day picks the next leap year", "0229", at(2027, 3, 1), day(2028, 2, 29)},
		{"leap day in a leap year", "0229", at(2028, 2, 28), day(2028, 2, 29)},
	} {
		msg := buildRequest(t)
		if err := msg.Field(15, tc.de15); err != nil {
			t.Fatal(err)
		}
		got, ok, err := iso8583.BusinessDate(msg, tc.now)
		if err != nil || !ok || !got.Equal(tc.want) {
			t.Errorf("%s: BusinessDate(%s, now %v) = %v, %v, %v, want %v", tc.name, tc.de15, tc.now, got, ok, err, tc.want)
		}
	}
	for _, bad := range []string{"1301", "0431", "0000", "1200"} {
		msg := buildRequest(t)
		_ = msg.Field(15, bad)
		if _, _, err := iso8583.BusinessDate(msg, at(2026, 12, 6)); err == nil {
			t.Errorf("DE15 %s was accepted", bad)
		}
	}
}

func TestBusinessDate_HoldsFarFromTheClock(t *testing.T) {
	for _, tc := range []struct {
		name, de15 string
		reference  time.Time
		want       time.Time
	}{
		{"two years ahead, date before the new year", "1231", time.Date(2029, 1, 3, 0, 0, 0, 0, time.UTC), time.Date(2028, 12, 31, 0, 0, 0, 0, time.UTC)},
		{"two years ahead, date after the new year", "0101", time.Date(2028, 12, 30, 0, 0, 0, 0, time.UTC), time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"two years back, mid year", "0615", time.Date(2024, 6, 20, 0, 0, 0, 0, time.UTC), time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)},
	} {
		msg := buildRequest(t)
		if err := msg.Field(15, tc.de15); err != nil {
			t.Fatal(err)
		}
		got, ok, err := iso8583.BusinessDate(msg, tc.reference)
		if err != nil || !ok || !got.Equal(tc.want) {
			t.Errorf("%s: BusinessDate(%s, reference %v) = %v, %v, %v, want %v", tc.name, tc.de15, tc.reference, got, ok, err, tc.want)
		}
	}
}
