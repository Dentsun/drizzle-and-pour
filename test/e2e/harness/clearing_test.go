package harness

import "testing"

func TestParseClearingFile_RefundCarriesItsTakeBack(t *testing.T) {
	raw := `{"type":"header","file_id":"f","business_date":"2026-12-02","version":1}
{"type":"record","seq":1,"lifecycle_id":"L1","kind":"refund","pan":"1","amount_minor":500,"currency":"USD","interchange_minor":9,"final":false,"mcc":"5814","merchant":"M"}
{"type":"trailer","record_count":1,"purchases_minor":0,"refunds_minor":500,"interchange_minor":-9,"net_minor":-491,"sha256":"x"}
`
	f, err := ParseClearingFile([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != 1 || f.Records[0].Kind != "refund" || f.Records[0].InterchangeMinor != 9 || f.Records[0].AmountMinor != 500 {
		t.Errorf("records %+v, want one refund of 500 with take-back 9", f.Records)
	}
	if f.Trailer.InterchangeMinor != -9 || f.Trailer.NetMinor != -491 || f.Trailer.RefundsMinor != 500 {
		t.Errorf("trailer %+v, want interchange -9, refunds 500, net -491", f.Trailer)
	}
}

func TestParseClearingFile_RejectsAFileWithoutATrailer(t *testing.T) {
	if _, err := ParseClearingFile([]byte(`{"type":"header"}` + "\n")); err == nil {
		t.Error("a one-line file parsed, want an error")
	}
}
