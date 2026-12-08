package dayclose

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

// maxFileBytes caps a clearing file; a longer body is malformed.
const maxFileBytes = 64 << 20

// The clearing file is JSON Lines: a header, one line per record, a trailer whose sha256 is the hex hash of every
// line before it, each with its newline.

type fileHeader struct {
	Type         string `json:"type"`
	BusinessDate string `json:"business_date"`
	Version      int    `json:"version"`
}

type fileTrailer struct {
	Type             string `json:"type"`
	RecordCount      int    `json:"record_count"`
	PurchasesMinor   int64  `json:"purchases_minor"`
	RefundsMinor     int64  `json:"refunds_minor"`
	InterchangeMinor int64  `json:"interchange_minor"`
	NetMinor         int64  `json:"net_minor"`
	SHA256           string `json:"sha256"`
}

// fileRecord is a record line of the stored copy, where pan_hmac has replaced pan.
type fileRecord struct {
	Type             string  `json:"type"`
	Seq              int32   `json:"seq"`
	LifecycleID      string  `json:"lifecycle_id"`
	Kind             string  `json:"kind"`
	PANHMAC          []byte  `json:"pan_hmac"`
	AmountMinor      int64   `json:"amount_minor"`
	Currency         string  `json:"currency"`
	InterchangeMinor int64   `json:"interchange_minor"`
	Final            bool    `json:"final"`
	MCC              string  `json:"mcc"`
	Merchant         string  `json:"merchant"`
	ApprovalCode     *string `json:"approval_code"`
}

// Why a file is rejected. Each names a check, never file content: errors and events must not carry a card number.
const (
	detailMalformed   = "malformed"
	detailHeader      = "header"
	detailChecksum    = "checksum"
	detailRecordCount = "record_count"
	detailRecord      = "record"
	detailTotals      = "totals"
)

// intake turns the raw body into the copy pour stores: the header and trailer as received, and each line that carries
// a pan re-encoded with pan_hmac (the HMAC's 32 bytes, base64) in its place. bodySHA is the hex hash of the raw lines
// before the trailer, the value the trailer must hold. ok is false when the body cannot be parsed: too long, a line
// that is not a JSON object, a record without a pan, or no trailer line.
func intake(raw, panKey []byte) (stored []byte, bodySHA string, ok bool) {
	if len(raw) == 0 || len(raw) > maxFileBytes {
		return nil, "", false
	}
	start := bytes.LastIndexByte(bytes.TrimSuffix(raw, []byte("\n")), '\n') + 1
	if start == 0 {
		return nil, "", false
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out) // one object and a newline; HTML escaping would rewrite a merchant's "&"
	enc.SetEscapeHTML(false)
	var lastType string
	for line := range bytes.Lines(raw) {
		line = bytes.TrimSuffix(line, []byte("\n"))
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) != nil || fields == nil {
			return nil, "", false
		}
		lastType = ""
		_ = json.Unmarshal(fields["type"], &lastType)
		_, hasPAN := fields["pan"]
		for k := range fields {
			if k != "pan" && strings.EqualFold(k, "pan") {
				return nil, "", false
			}
		}
		if lastType != "record" && !hasPAN {
			out.Write(line)
			out.WriteByte('\n')
			continue
		}
		var number string
		if json.Unmarshal(fields["pan"], &number) != nil || number == "" {
			return nil, "", false
		}
		delete(fields, "pan")
		hmac, err := json.Marshal(pan.Hash(panKey, number))
		if err != nil {
			return nil, "", false
		}
		fields["pan_hmac"] = hmac
		if enc.Encode(fields) != nil {
			return nil, "", false
		}
	}
	if lastType != "trailer" {
		return nil, "", false
	}
	sum := sha256.Sum256(raw[:start])
	return out.Bytes(), hex.EncodeToString(sum[:]), true
}

// validate checks a stored copy against its own trailer and the date it was fetched for, and returns its records.
// detail is empty for a good file and names the first failed check otherwise.
func validate(stored []byte, bodySHA *string, businessDate string) (records []fileRecord, detail string) {
	if stored == nil || bodySHA == nil {
		return nil, detailMalformed
	}
	lines := bytes.Split(bytes.TrimSuffix(stored, []byte("\n")), []byte("\n"))
	if len(lines) < 2 {
		return nil, detailMalformed
	}
	var h fileHeader
	if json.Unmarshal(lines[0], &h) != nil || h.Type != "header" || h.Version != 1 || h.BusinessDate != businessDate {
		return nil, detailHeader
	}
	var tr fileTrailer
	if json.Unmarshal(lines[len(lines)-1], &tr) != nil || tr.Type != "trailer" {
		return nil, detailMalformed
	}
	if *bodySHA != tr.SHA256 {
		return nil, detailChecksum
	}
	body := lines[1 : len(lines)-1]
	if len(body) != tr.RecordCount {
		return nil, detailRecordCount
	}
	var purchases, refunds, purchaseIC, takeBacks int64
	seen := make(map[int32]bool, len(body))
	records = make([]fileRecord, 0, len(body))
	for _, line := range body {
		var r fileRecord
		// The system is USD only, so a record in any other currency cannot be summed or posted.
		if json.Unmarshal(line, &r) != nil || r.Type != "record" || len(r.PANHMAC) != 32 || seen[r.Seq] ||
			r.Currency != "USD" || r.AmountMinor <= 0 || r.InterchangeMinor < 0 || r.InterchangeMinor > r.AmountMinor {
			return nil, detailRecord
		}
		seen[r.Seq] = true
		// The sums come from an outside file, so each add is checked before it is made. A refund's interchange is its
		// take-back (ADR 0099).
		var ok bool
		switch r.Kind {
		case "purchase":
			ok = addChecked(&purchases, r.AmountMinor) && addChecked(&purchaseIC, r.InterchangeMinor)
		case "refund":
			ok = addChecked(&refunds, r.AmountMinor) && addChecked(&takeBacks, r.InterchangeMinor)
		default:
			return nil, detailRecord
		}
		if !ok {
			return nil, detailTotals
		}
		records = append(records, r)
	}
	// Every interchange is at most its amount, so each bracket is in [0, MaxInt64] and neither line can overflow.
	interchange := purchaseIC - takeBacks
	net := (purchases - purchaseIC) - (refunds - takeBacks)
	if purchases != tr.PurchasesMinor || refunds != tr.RefundsMinor || interchange != tr.InterchangeMinor || net != tr.NetMinor {
		return nil, detailTotals
	}
	return records, ""
}

// addChecked adds v (>= 0) to *sum unless that would overflow int64.
func addChecked(sum *int64, v int64) bool {
	if v > math.MaxInt64-*sum {
		return false
	}
	*sum += v
	return true
}
