package dayclose

import (
	"bytes"
	"strings"
	"testing"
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
