package dayclose

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

const (
	headerLine  = `{"type":"header","file_id":"NS-1","business_date":"2026-12-05","version":1}` + "\n"
	trailerLine = `{"type":"trailer","record_count":0,"purchases_minor":0,"refunds_minor":0,"interchange_minor":0,"net_minor":0,"sha256":"x"}` + "\n"
	cardNumber  = "9999420000000012"
)

func TestIntake_Unparsable_NotStored(t *testing.T) {
	for name, body := range map[string]string{
		"empty":              "",
		"header only":        headerLine,
		"no trailer":         headerLine + `{"type":"record","seq":1,"pan":"` + cardNumber + `"}` + "\n",
		"line not JSON":      headerLine + "not json\n" + trailerLine,
		"blank line":         headerLine + "\n" + trailerLine,
		"record without pan": headerLine + `{"type":"record","seq":1}` + "\n" + trailerLine,
		"pan not a string":   headerLine + `{"type":"record","seq":1,"pan":42}` + "\n" + trailerLine,
		"second pan key":     headerLine + `{"type":"record","pan":"` + cardNumber + `","PAN":"` + cardNumber + `"}` + "\n" + trailerLine,
		"over the size cap":  headerLine + strings.Repeat(" ", maxFileBytes) + trailerLine,
	} {
		if stored, _, ok := intake([]byte(body), make([]byte, 32)); ok || stored != nil {
			t.Errorf("%s: stored %d bytes, want none", name, len(stored))
		}
	}
}

func TestIntake_NoFinalNewline_TrailerIsLastLine(t *testing.T) {
	record := `{"type":"record","seq":1,"pan":"` + cardNumber + `","merchant":"A & B"}` + "\n"
	stored, bodySHA, ok := intake([]byte(headerLine+record+strings.TrimSuffix(trailerLine, "\n")), make([]byte, 32))
	if !ok || bodySHA == "" {
		t.Fatal("not stored")
	}
	if bytes.Contains(stored, []byte(cardNumber)) || !bytes.Contains(stored, []byte(`"pan_hmac":`)) || !bytes.Contains(stored, []byte("A & B")) {
		t.Fatalf("stored copy %s: want pan_hmac, no card number, the merchant unescaped", stored)
	}
}

// storedFile builds a stored copy whose trailer sha256 is "x": validate compares only that with the bodySHA it is given.
func storedFile(recs []fileRecord, tr fileTrailer) []byte {
	var buf bytes.Buffer
	buf.WriteString(headerLine)
	enc := json.NewEncoder(&buf)
	for i, r := range recs {
		r.Type, r.Seq, r.PANHMAC, r.Currency = "record", int32(i+1), make([]byte, 32), "USD"
		_ = enc.Encode(r)
	}
	tr.Type, tr.RecordCount, tr.SHA256 = "trailer", len(recs), "x"
	_ = enc.Encode(tr)
	return buf.Bytes()
}

func validateFile(recs []fileRecord, tr fileTrailer) ([]fileRecord, string) {
	sha := "x"
	return validate(storedFile(recs, tr), &sha, "2026-12-05")
}

// takeBackDay is a purchase of 540 with interchange 12 and a refund of 100 that takes back 2.
func takeBackDay() ([]fileRecord, fileTrailer) {
	return []fileRecord{{Kind: "purchase", AmountMinor: 540, InterchangeMinor: 12}, {Kind: "refund", AmountMinor: 100, InterchangeMinor: 2}},
		fileTrailer{PurchasesMinor: 540, RefundsMinor: 100, InterchangeMinor: 10, NetMinor: 430}
}

// A refund line carrying interchange was rejected before ADR 0099; it is now the refund's take-back.
func TestFile_RefundTakeBack_Accepted(t *testing.T) {
	recs, tr := takeBackDay()
	got, detail := validateFile(recs, tr)
	if detail != "" || len(got) != 2 || got[1].InterchangeMinor != 2 {
		t.Fatalf("validate = %d records, detail %q; want 2 records with the take-back kept, no detail", len(got), detail)
	}
}

func TestFile_RefundTakeBackAboveAmount_Rejected(t *testing.T) {
	for name, takeBack := range map[string]int64{"above the amount": 101, "negative": -1} {
		t.Run(name, func(t *testing.T) {
			recs := []fileRecord{{Kind: "refund", AmountMinor: 100, InterchangeMinor: takeBack}}
			tr := fileTrailer{RefundsMinor: 100, InterchangeMinor: -takeBack, NetMinor: -100 + takeBack}
			if _, detail := validateFile(recs, tr); detail != detailRecord {
				t.Fatalf("detail %q, want %q", detail, detailRecord)
			}
		})
	}
}

func TestFile_TrailerNetOfRefundTakeBack(t *testing.T) {
	recs, tr := takeBackDay()
	if _, detail := validateFile(recs, tr); detail != "" {
		t.Fatalf("net trailer: detail %q, want none", detail)
	}
	tr.InterchangeMinor, tr.NetMinor = 14, 426
	if _, detail := validateFile(recs, tr); detail != detailTotals {
		t.Fatalf("gross trailer: detail %q, want %q", detail, detailTotals)
	}
}

func TestFile_RefundOnlyDay_NegativeTrailerInterchange_Accepted(t *testing.T) {
	recs := []fileRecord{{Kind: "refund", AmountMinor: 100, InterchangeMinor: 3}}
	got, detail := validateFile(recs, fileTrailer{RefundsMinor: 100, InterchangeMinor: -3, NetMinor: -97})
	if detail != "" || len(got) != 1 {
		t.Fatalf("validate = %d records, detail %q; want 1 record, no detail", len(got), detail)
	}
}

func TestFile_TrailerMismatch_Rejected(t *testing.T) {
	recs, tr := takeBackDay()
	tr.NetMinor++
	if _, detail := validateFile(recs, tr); detail != detailTotals {
		t.Fatalf("detail %q, want %q", detail, detailTotals)
	}
}

func TestNet_Property_PurchasesMinusRefundsMinusInterchange(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 20).Draw(t, "n")
		recs := make([]fileRecord, n)
		var tr fileTrailer
		var takeBacks int64
		for i := range recs {
			amount := rapid.Int64Range(1, 1e9).Draw(t, "amount")
			r := fileRecord{Kind: rapid.SampledFrom([]string{"purchase", "refund"}).Draw(t, "kind"), AmountMinor: amount,
				InterchangeMinor: rapid.Int64Range(0, amount).Draw(t, "interchange")}
			if r.Kind == "purchase" {
				tr.PurchasesMinor += r.AmountMinor
				tr.InterchangeMinor += r.InterchangeMinor
			} else {
				tr.RefundsMinor += r.AmountMinor
				tr.InterchangeMinor -= r.InterchangeMinor
				takeBacks += r.InterchangeMinor
			}
			recs[i] = r
		}
		tr.NetMinor = tr.PurchasesMinor - tr.RefundsMinor - tr.InterchangeMinor
		if got, detail := validateFile(recs, tr); detail != "" || len(got) != n {
			t.Fatalf("net trailer %+v: %d records, detail %q; want %d records, no detail", tr, len(got), detail, n)
		}
		if takeBacks > 0 {
			gross := tr
			gross.InterchangeMinor += 2 * takeBacks
			gross.NetMinor = gross.PurchasesMinor - gross.RefundsMinor - gross.InterchangeMinor
			if _, detail := validateFile(recs, gross); detail != detailTotals {
				t.Fatalf("gross trailer %+v: detail %q, want %q", gross, detail, detailTotals)
			}
		}
		for i, r := range recs {
			if r.Kind != "refund" {
				continue
			}
			over := slices.Clone(recs)
			over[i].InterchangeMinor = r.AmountMinor + 1
			if _, detail := validateFile(over, tr); detail != detailRecord {
				t.Fatalf("take-back above amount: detail %q, want %q", detail, detailRecord)
			}
			break
		}
	})
}
