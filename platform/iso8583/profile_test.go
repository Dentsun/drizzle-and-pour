package iso8583_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

const (
	testLifecycle = "000000000012345"
	originalData  = "0100" + "000123" + "1204153045" + "00000012345" + "00000000000"
	replacement   = "000000000500" + "000000000000000000000000000000"
)

func withChipData() map[int]string {
	m := map[int]string{55: "9F2608AABBCCDDEEFF0011"}
	for de, v := range authRequest {
		m[de] = v
	}
	return m
}

// profileMessages holds one realistic message per type, as DE number to wire value.
var profileMessages = []struct {
	mti    string
	fields map[int]string
}{
	{"0100", withChipData()},
	{"0110", map[int]string{
		2: testPAN, 3: "000000", 4: "1250", 7: "1204153045", 11: "000123", 32: "00012345",
		37: "334455667788", 38: "A1B2C3", 39: "00", 41: "TERM0001", 49: "840", 62: testLifecycle,
	}},
	{"0400", map[int]string{
		2: testPAN, 3: "000000", 4: "1250", 7: "1204153100", 11: "000124", 32: "00012345",
		37: "334455667788", 41: "TERM0001", 42: "MERCHANT0000001", 49: "840", 62: testLifecycle,
		90: originalData, 95: replacement,
	}},
	{"0410", map[int]string{
		2: testPAN, 3: "000000", 4: "1250", 7: "1204153100", 11: "000124", 32: "00012345",
		37: "334455667788", 39: "00", 41: "TERM0001", 49: "840", 62: testLifecycle,
	}},
	{"0800", map[int]string{7: "1204153200", 11: "000125", 70: "001"}},
	{"0810", map[int]string{7: "1204153200", 11: "000125", 39: "00", 70: "001"}},
}

func TestPackUnpack_RoundTrip(t *testing.T) {
	for _, tc := range profileMessages {
		t.Run(tc.mti, func(t *testing.T) {
			msg := moov.NewMessage(iso8583.Spec())
			msg.MTI(tc.mti)
			for de, v := range tc.fields {
				if err := msg.Field(de, v); err != nil {
					t.Fatalf("set DE%d: %v", de, err)
				}
			}
			packed, err := iso8583.Pack(msg)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			got, err := iso8583.Unpack(packed)
			if err != nil {
				t.Fatalf("unpack: %v", err)
			}
			if mti, _ := got.GetMTI(); mti != tc.mti {
				t.Errorf("MTI = %q, want %q", mti, tc.mti)
			}
			t.Logf("%s packed %d bytes", tc.mti, len(packed))
			for de := 2; de <= 128; de++ {
				want, ok := tc.fields[de]
				if got.GetField(de) == nil {
					if ok {
						t.Errorf("DE%d missing", de)
					}
					continue
				}
				v, err := got.GetString(de)
				if err != nil {
					t.Fatalf("get DE%d: %v", de, err)
				}
				shown := v
				if de == 2 {
					shown = maskPAN(v)
				}
				t.Logf("  DE%-2d = %q", de, shown)
				if !ok || v != want {
					t.Errorf("DE%d = %q, want %q (expected=%v)", de, v, want, ok)
				}
			}
		})
	}
}

func TestPack_RejectsWhatUnpackWouldRefuse(t *testing.T) {
	msg := buildRequest(t)
	if err := msg.Field(11, "00012X"); err != nil {
		t.Fatalf("set DE11: %v", err)
	}
	_, err := iso8583.Pack(msg)
	if err == nil {
		t.Fatal("expected an error for a non-digit STAN, got nil")
	}
	if strings.Contains(err.Error(), testPAN) {
		t.Errorf("error exposes the PAN: %v", err)
	}
}

func TestFraming_SplitAcrossReads(t *testing.T) {
	first, second := []byte(goldenRequest), []byte("0800"+"0000000000000000")
	var wire bytes.Buffer
	for _, p := range [][]byte{first, second} {
		if err := iso8583.WriteFrame(&wire, p); err != nil {
			t.Fatalf("write frame: %v", err)
		}
	}
	if want := len(first) + 2 + len(second) + 2; wire.Len() != want {
		t.Fatalf("wire length = %d, want %d", wire.Len(), want)
	}
	if h := wire.Bytes()[:2]; int(h[0])<<8|int(h[1]) != len(first) {
		t.Errorf("header = % x, want big-endian %d", h, len(first))
	}

	r := iotest.OneByteReader(&wire)
	for i, want := range [][]byte{first, second} {
		got, err := iso8583.ReadFrame(r)
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("frame %d = %q, want %q", i, got, want)
		}
	}
}

func TestFraming_TruncatedBodyIsAnError(t *testing.T) {
	var wire bytes.Buffer
	if err := iso8583.WriteFrame(&wire, []byte(goldenRequest)); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	if _, err := iso8583.ReadFrame(bytes.NewReader(wire.Bytes()[:20])); err == nil {
		t.Error("expected an error for a frame cut mid-body, got nil")
	}
}

func TestFraming_OversizedFrameRefused(t *testing.T) {
	if err := iso8583.WriteFrame(&bytes.Buffer{}, make([]byte, 65536)); err == nil {
		t.Error("expected an error for a 65536-byte frame, got nil")
	}
}

func TestDE62_LifecycleIDRoundTrip(t *testing.T) {
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0400")
	if id, err := iso8583.LifecycleID(msg); err != nil || id != "" {
		t.Fatalf("absent DE62 = %q, %v; want empty and no error", id, err)
	}
	if err := iso8583.SetLifecycleID(msg, testLifecycle); err != nil {
		t.Fatalf("set: %v", err)
	}
	packed, err := iso8583.Pack(msg)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	got, err := iso8583.Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if id, err := iso8583.LifecycleID(got); err != nil || id != testLifecycle {
		t.Errorf("LifecycleID = %q, %v; want %q", id, err, testLifecycle)
	}
}

func TestDE62_MalformedLifecycleIDRefused(t *testing.T) {
	for name, id := range map[string]string{"short": "12345", "long": testLifecycle + "0", "letters": "00000000001234X"} {
		t.Run(name, func(t *testing.T) {
			msg := moov.NewMessage(iso8583.Spec())
			msg.MTI("0400")
			if err := iso8583.SetLifecycleID(msg, id); err == nil {
				t.Error("SetLifecycleID accepted it")
			}
			raw := strings.Replace(goldenRequest, "015"+testLifecycle, fmt.Sprintf("%03d%s", len(id), id), 1)
			if _, err := iso8583.Unpack([]byte(raw)); err == nil {
				t.Error("Unpack accepted it")
			}
		})
	}
}

func TestDE95_NewTotalRoundTrip(t *testing.T) {
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0400")
	if _, ok, err := iso8583.NewTotal(msg); ok || err != nil {
		t.Fatalf("absent DE95: ok=%v err=%v; want not present", ok, err)
	}
	if err := iso8583.SetNewTotal(msg, 500); err != nil {
		t.Fatalf("set: %v", err)
	}
	if v, _ := msg.GetString(95); v != replacement {
		t.Errorf("DE95 = %q, want %q", v, replacement)
	}
	packed, err := iso8583.Pack(msg)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	got, err := iso8583.Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if total, ok, err := iso8583.NewTotal(got); err != nil || !ok || total != 500 {
		t.Errorf("NewTotal = %d, %v, %v; want 500, true", total, ok, err)
	}
	for _, bad := range []int64{-1, 1_000_000_000_000} {
		if err := iso8583.SetNewTotal(msg, bad); err == nil {
			t.Errorf("SetNewTotal(%d) accepted it", bad)
		}
	}
}

func TestDE90_OriginalDataRoundTrip(t *testing.T) {
	got, err := iso8583.OriginalData("0100", "000123", "1204153045", "00012345")
	if err != nil || got != originalData {
		t.Fatalf("OriginalData = %q, %v; want %q", got, err, originalData)
	}
	ref, err := iso8583.ParseOriginalData(got)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := iso8583.Original{MTI: "0100", STAN: "000123", Time: "1204153045", AcquirerID: "00000012345"}
	if ref != want {
		t.Errorf("parsed = %+v, want %+v", ref, want)
	}
	if _, err := iso8583.ParseOriginalData(got[:41]); err == nil {
		t.Error("a 41-character DE90 parsed")
	}
	if _, err := iso8583.OriginalData("0100", "000123", "1204153045", "123456789012"); err == nil {
		t.Error("a 12-digit acquirer ID was accepted")
	}
}

func TestMerchantID_TrimmedCompare(t *testing.T) {
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0100")
	if err := msg.Field(42, "SHOP42"); err != nil {
		t.Fatalf("set DE42: %v", err)
	}
	packed, err := iso8583.Pack(msg)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if !strings.Contains(string(packed), "SHOP42         ") {
		t.Fatalf("DE42 is not space padded to 15: %q", packed)
	}
	got, err := iso8583.Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	id, err := iso8583.MerchantID(got)
	if err != nil || id != "SHOP42" {
		t.Errorf("MerchantID = %q, %v; want SHOP42", id, err)
	}
	for _, other := range []string{"SHOP42", "SHOP42         ", " SHOP42"} {
		if !iso8583.SameMerchant(id, other) {
			t.Errorf("SameMerchant(%q, %q) = false", id, other)
		}
	}
	if iso8583.SameMerchant(id, "SHOP43") || iso8583.SameMerchant(id, "shop42") {
		t.Error("different merchants compared equal")
	}
}

func TestNewReply_EchoesTheProfileFields(t *testing.T) {
	for _, tc := range profileMessages {
		if tc.mti[2] == '1' {
			continue
		}
		t.Run(tc.mti, func(t *testing.T) {
			req := moov.NewMessage(iso8583.Spec())
			req.MTI(tc.mti)
			for de, v := range tc.fields {
				if err := req.Field(de, v); err != nil {
					t.Fatalf("set DE%d: %v", de, err)
				}
			}
			reply, err := iso8583.NewReply(req, "00")
			if err != nil {
				t.Fatalf("reply: %v", err)
			}
			mti, _ := reply.GetMTI()
			if want := tc.mti[:2] + "1" + tc.mti[3:]; mti != want {
				t.Errorf("reply MTI = %q, want %q", mti, want)
			}
			if code, _ := reply.GetString(39); code != "00" {
				t.Errorf("DE39 = %q, want 00", code)
			}
			for _, de := range []int{2, 3, 4, 7, 11, 32, 37, 41, 49, 62, 70} {
				if (req.GetField(de) == nil) != (reply.GetField(de) == nil) {
					t.Errorf("DE%d echoed=%v, request had it=%v", de, reply.GetField(de) != nil, req.GetField(de) != nil)
				}
			}
			for _, de := range []int{42, 43, 48, 90, 95} {
				if reply.GetField(de) != nil {
					t.Errorf("DE%d must not be echoed", de)
				}
			}
			packed, err := iso8583.Pack(reply)
			if err != nil {
				t.Fatalf("pack reply: %v", err)
			}
			if _, err := iso8583.Unpack(packed); err != nil {
				t.Errorf("reply does not unpack: %v", err)
			}
		})
	}
}

func TestNewReply_ApprovalCodeAndBadInput(t *testing.T) {
	req := buildRequest(t)
	reply, err := iso8583.NewReply(req, "00")
	if err != nil {
		t.Fatalf("reply: %v", err)
	}
	if err := reply.Field(38, "A1B2C3"); err != nil {
		t.Fatalf("set DE38: %v", err)
	}
	packed, err := iso8583.Pack(reply)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if got, err := iso8583.Unpack(packed); err != nil {
		t.Errorf("unpack: %v", err)
	} else if v, _ := got.GetString(38); v != "A1B2C3" {
		t.Errorf("DE38 = %q, want A1B2C3", v)
	}
	if _, err := iso8583.NewReply(req, "0"); err == nil {
		t.Error("a one-character response code was accepted")
	}
	notRequest := moov.NewMessage(iso8583.Spec())
	notRequest.MTI("0110")
	if _, err := iso8583.NewReply(notRequest, "00"); err == nil {
		t.Error("a reply was built for a reply")
	}
}
