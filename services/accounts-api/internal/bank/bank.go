// Package bank checks and reads the bank's ACH webhook (ADR 0089): the HMAC signature over the raw body, then the
// deposit or return it carries.
package bank

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/google/uuid"
)

// Message kinds, as the bank_transfers table and the bank_transfer.applied event name them.
const (
	KindDeposit = "deposit"
	KindReturn  = "return"
)

const (
	maxIDBytes = 255
	// maxLedgerKey is the ledger's cap on an idempotency key.
	maxLedgerKey = 256
)

// Message is one checked bank message. ID is a deposit's bank_transfer_id or a return's return_id: the dedupe key.
type Message struct {
	Kind        string
	ID          string
	AccountID   uuid.UUID // deposits only
	ReturnOf    string    // returns only
	AmountMinor int64
}

// LedgerKey is the ledger posting's idempotency key.
func (m Message) LedgerKey() string {
	if m.Kind == KindReturn {
		return "achr:" + m.ID
	}
	return "ach:" + m.ID
}

// Sign is the X-Drizzle-Signature value for body: "sha256=" and the lowercase hex HMAC-SHA256 keyed by secret.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether header signs body under secret, in constant time. An empty secret verifies nothing, since
// anyone can compute that HMAC.
func Verify(secret, body []byte, header string) bool {
	return len(secret) > 0 && hmac.Equal([]byte(header), []byte(Sign(secret, body)))
}

var errMalformed = errors.New("the body is not a deposit or a return")

// deposit and refund are the two bodies in api/openapi.yaml (BankDeposit, BankReturn), written here because the
// generated code leaves the route out (api/oapi-codegen.yaml says why).
type deposit struct {
	Type           string    `json:"type"`
	BankTransferID string    `json:"bank_transfer_id"`
	AccountID      uuid.UUID `json:"account_id"`
	AmountMinor    int64     `json:"amount_minor"`
}

type refund struct {
	Type        string `json:"type"`
	ReturnID    string `json:"return_id"`
	ReturnOf    string `json:"return_of"`
	AmountMinor int64  `json:"amount_minor"`
}

// Parse reads a verified body strictly: no unknown fields, no trailing data, IDs of printable ASCII whose ledger key
// fits, and a positive amount.
func Parse(body []byte) (Message, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return Message{}, errMalformed
	}
	var m Message
	switch head.Type {
	case KindDeposit:
		var d deposit
		if err := strict(body, &d); err != nil || d.AccountID == uuid.Nil {
			return Message{}, errMalformed
		}
		m = Message{Kind: KindDeposit, ID: d.BankTransferID, AccountID: d.AccountID, AmountMinor: d.AmountMinor}
	case KindReturn:
		var r refund
		if err := strict(body, &r); err != nil || !validID(r.ReturnOf) {
			return Message{}, errMalformed
		}
		m = Message{Kind: KindReturn, ID: r.ReturnID, ReturnOf: r.ReturnOf, AmountMinor: r.AmountMinor}
	default:
		return Message{}, errMalformed
	}
	if !validID(m.ID) || len(m.LedgerKey()) > maxLedgerKey || m.AmountMinor < 1 {
		return Message{}, errMalformed
	}
	return m, nil
}

func strict(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errMalformed
	}
	return nil
}

// validID is 1 to 255 bytes of printable ASCII: a text column refuses a NUL byte.
func validID(s string) bool {
	if len(s) < 1 || len(s) > maxIDBytes {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
