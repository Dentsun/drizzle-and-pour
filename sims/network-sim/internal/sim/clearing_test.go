package sim

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestInterchange_FlatHalfUp(t *testing.T) {
	for _, tc := range []struct{ amount, want int64 }{
		{540, 13}, // 1.5% is 8.10, so 8 plus 5
		{100, 7},  // 1.50 is exactly half a cent above 1, so 2 plus 5
		{1, 1},    // 0 plus 5 is capped at the amount: the ledger refuses interchange above it
		{3, 3},    // capped
		{333, 10}, // 4.995 rounds half up to 5, plus 5
		{10_000, 155},
	} {
		if got := purchaseInterchange("flat", tc.amount, "5814", entryModeTap, mainCard); got != tc.want {
			t.Errorf("flat on %d = %d, want %d", tc.amount, got, tc.want)
		}
	}
}

func TestInterchange_OffIsZero(t *testing.T) {
	for _, amount := range []int64{1, 540, 999_999_999_999} {
		if got := purchaseInterchange("off", amount, "5814", entryModeTap, agentCard); got != 0 {
			t.Errorf("off on %d = %d, want 0", amount, got)
		}
	}
}

func TestInterchange_HugeAmountDoesNotOverflow(t *testing.T) {
	// The agent rate has the most basis points, so the largest product.
	if got := purchaseInterchange("rules", maxAmount, "5999", entryModeOnline, agentCard); got != 25_000_000_010 {
		t.Errorf("the agent rate on the largest amount = %d, want 25000000010", got)
	}
	if got := purchaseInterchange("flat", maxAmount, "5999", entryModeOnline, mainCard); got <= 0 || got > maxAmount {
		t.Errorf("flat on the largest amount = %d", got)
	}
}

func fileOf(t *testing.T, records ...fileRecord) []byte {
	t.Helper()
	b, _, err := buildFile("0193aaaa-0000-7000-8000-000000000001", "2026-12-05", records)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClearingFile_TrailerTotalsAndHash(t *testing.T) {
	b := fileOf(t,
		fileRecord{Type: "record", Seq: 1, LifecycleID: "000000000000001", Kind: "purchase", PAN: "9999420000000012", AmountMinor: 540, Currency: "USD", InterchangeMinor: 13, Final: true, MCC: "5814", Merchant: "CORNER COFFEE SF", ApprovalCode: "APPR01"},
		fileRecord{Type: "record", Seq: 2, LifecycleID: "000000000000001", Kind: "refund", PAN: "9999420000000012", AmountMinor: 100, Currency: "USD", MCC: "5814", Merchant: "CORNER COFFEE SF", ApprovalCode: "APPR01"},
	)
	lines := bytes.SplitAfter(b, []byte("\n"))
	if len(lines) != 5 || len(lines[4]) != 0 || !bytes.HasSuffix(b, []byte("\n")) {
		t.Fatalf("want header, two records, trailer, each ending in a newline: %q", b)
	}
	var tr fileTrailer
	if err := json.Unmarshal(lines[3], &tr); err != nil {
		t.Fatal(err)
	}
	want := fileTrailer{Type: "trailer", RecordCount: 2, PurchasesMinor: 540, RefundsMinor: 100, InterchangeMinor: 13, NetMinor: 540 - 100 - 13}
	got := tr
	got.SHA256 = ""
	if got != want {
		t.Errorf("trailer = %+v, want %+v", got, want)
	}
	// The hash covers every line before the trailer, each with its newline.
	sum := sha256.Sum256(bytes.Join(lines[:3], nil))
	if tr.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 = %s, want %x", tr.SHA256, sum)
	}
	if !strings.HasPrefix(string(lines[0]), `{"type":"header","file_id":"0193aaaa-0000-7000-8000-000000000001","business_date":"2026-12-05","version":1}`) {
		t.Errorf("header = %s", lines[0])
	}
	if !strings.Contains(string(lines[1]), `"approval_code":"APPR01"`) || !strings.Contains(string(lines[1]), `"final":true`) {
		t.Errorf("record line = %s", lines[1])
	}
}

func TestRefund_FileLineAndTrailerCarryTakeBack(t *testing.T) {
	purchase := fileRecord{Type: "record", Seq: 1, LifecycleID: "000000000000001", Kind: "purchase", PAN: "9999420000000012", AmountMinor: 540, Currency: "USD", InterchangeMinor: 12, Final: true, MCC: "5814", Merchant: "CORNER COFFEE SF", ApprovalCode: "APPR01"}
	refund := fileRecord{Type: "record", Seq: 2, LifecycleID: "000000000000001", Kind: "refund", PAN: "9999420000000012", AmountMinor: 100, Currency: "USD", InterchangeMinor: 2, MCC: "5814", Merchant: "CORNER COFFEE SF", ApprovalCode: "APPR01"}
	refundOnly := refund
	refundOnly.Seq = 1
	for _, tc := range []struct {
		name    string
		records []fileRecord
		want    fileTrailer
	}{
		{"same day", []fileRecord{purchase, refund}, fileTrailer{Type: "trailer", RecordCount: 2, PurchasesMinor: 540, RefundsMinor: 100, InterchangeMinor: 10, NetMinor: 430}},
		{"refund only", []fileRecord{refundOnly}, fileTrailer{Type: "trailer", RecordCount: 1, RefundsMinor: 100, InterchangeMinor: -2, NetMinor: -98}},
	} {
		lines := bytes.SplitAfter(fileOf(t, tc.records...), []byte("\n"))
		last := len(lines) - 2 // the final split is empty after the trailer's newline
		if !strings.Contains(string(lines[last-1]), `"kind":"refund"`) || !strings.Contains(string(lines[last-1]), `"interchange_minor":2`) {
			t.Errorf("%s: the refund line is %s, want its take-back of 2", tc.name, lines[last-1])
		}
		var tr fileTrailer
		if err := json.Unmarshal(lines[last], &tr); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(bytes.Join(lines[:last], nil))
		if tr.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: sha256 = %s, want %x", tc.name, tr.SHA256, sum)
		}
		tr.SHA256 = ""
		if tr != tc.want {
			t.Errorf("%s: trailer = %+v, want %+v", tc.name, tr, tc.want)
		}
	}
}

func TestClearingFile_EmptyDayIsAHeaderAndATrailer(t *testing.T) {
	lines := bytes.Split(bytes.TrimSuffix(fileOf(t), []byte("\n")), []byte("\n"))
	if len(lines) != 2 || !strings.Contains(string(lines[1]), `"record_count":0`) || !strings.Contains(string(lines[1]), `"net_minor":0`) {
		t.Errorf("an empty day is %q", lines)
	}
}

func TestClearingFile_ForcePostHasNoApprovalCode(t *testing.T) {
	b := fileOf(t, fileRecord{Type: "record", Seq: 1, LifecycleID: "000000000000007", Kind: "purchase", PAN: "9999420000000012", AmountMinor: 1200, Currency: "USD", Final: true, MCC: "5814", Merchant: "X & Y"})
	if strings.Contains(string(b), "approval_code") || !strings.Contains(string(b), `"merchant":"X & Y"`) {
		t.Errorf("a force post line: %s", b)
	}
}

func TestCorrupt_ControlTotalLeavesTheHashValid(t *testing.T) {
	b := fileOf(t, fileRecord{Type: "record", Seq: 1, LifecycleID: "000000000000001", Kind: "purchase", PAN: "9999420000000012", AmountMinor: 540, Currency: "USD", Final: true, MCC: "5814", Merchant: "M"})
	got, err := corrupt(b, Faults{BadControlTotal: true})
	if err != nil {
		t.Fatal(err)
	}
	cut := func(b []byte) ([]byte, fileTrailer) {
		i := bytes.LastIndex(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) + 1
		var tr fileTrailer
		if err := json.Unmarshal(b[i:], &tr); err != nil {
			t.Fatal(err)
		}
		return b[:i], tr
	}
	head, was := cut(b)
	gotHead, tr := cut(got)
	if !bytes.Equal(head, gotHead) || tr.SHA256 != was.SHA256 {
		t.Error("a bad control total must change only the trailer's totals, so the hash still matches the lines")
	}
	if tr.PurchasesMinor == was.PurchasesMinor || tr.NetMinor == was.NetMinor {
		t.Errorf("trailer totals are %+v, still the file's %+v", tr, was)
	}
	if again, _ := corrupt(b, Faults{}); !bytes.Equal(again, b) {
		t.Error("with no fault the file is served as cut")
	}
}

func TestCorrupt_BadChecksumChangesOnlyTheHash(t *testing.T) {
	b := fileOf(t)
	got, err := corrupt(b, Faults{BadChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(got, b) {
		t.Fatal("the checksum was not changed")
	}
	var was, now fileTrailer
	_ = json.Unmarshal(b[bytes.LastIndex(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))+1:], &was)
	_ = json.Unmarshal(got[bytes.LastIndex(bytes.TrimSuffix(got, []byte("\n")), []byte("\n"))+1:], &now)
	was.SHA256, now.SHA256 = "", ""
	if was != now {
		t.Errorf("trailer totals changed: %+v vs %+v", now, was)
	}
}
