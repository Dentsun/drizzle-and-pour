package sim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

// Clearing (ADR 0063). The network owns the calendar: a day is whatever was cut into that day's file. Captures, refunds
// and force-posts queue records against the open business date; closing the day cuts them into one file, computes
// interchange, and opens the next date.

var (
	// ErrInvalidState means the authorization's state does not allow the call: never approved, reversed, or already
	// closed by a final capture.
	ErrInvalidState = errors.New("invalid state")
	// ErrAmountExceedsLimit means captures would pass the authorized amount, or refunds the amount captured.
	ErrAmountExceedsLimit = errors.New("amount exceeds limit")
	// ErrDateNotOpen means a close named a date that is not the open one or an earlier one.
	ErrDateNotOpen = errors.New("date not open")
	// ErrIdempotencyConflict means a source already made a record or file for a different request.
	ErrIdempotencyConflict = errors.New("idempotency conflict")
)

const dateLayout = "2006-01-02"

// openDate returns the open business date, seeding it from the clock on first use.
func (s *Sim) openDate(ctx context.Context, q *db.Queries) (time.Time, error) {
	d, err := q.GetOpenDate(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		y, m, day := s.clock.Now().UTC().Date()
		if err = q.SeedBusinessDate(ctx, time.Date(y, m, day, 0, 0, 0, 0, time.UTC)); err == nil {
			d, err = q.GetOpenDate(ctx)
		}
	}
	return d, err
}

// CaptureRequest is the body of a capture on either API.
type CaptureRequest struct {
	LifecycleID string `json:"lifecycle_id"`
	AmountMinor int64  `json:"amount_minor"`
	// Final is required: true when no further capture of the authorization will follow.
	Final *bool `json:"final"`
}

// RefundRequest is the body of a refund on either API.
type RefundRequest struct {
	LifecycleID string `json:"lifecycle_id"`
	AmountMinor int64  `json:"amount_minor"`
}

// ForcePostRequest is a clearing record for a card with no authorization.
type ForcePostRequest struct {
	PAN         string `json:"pan"`
	Expiry      string `json:"expiry"`
	AmountMinor int64  `json:"amount_minor"`
	MCC         string `json:"mcc"`
	// Merchant is the name the file carries.
	Merchant string `json:"merchant"`
}

// Queued is a record that is waiting for its day's file.
type Queued struct {
	ID           int64
	BusinessDate time.Time
	// LifecycleID is the record's, which a force post gets from the simulator.
	LifecycleID string
}

// QueueCapture queues a purchase record for a lifecycle. merchant, when set, is the only merchant whose authorization
// may be captured (another's is not found). capped enforces the contract's limit, that captures stay within the
// authorized amount; the control API leaves it off so a scripted merchant can clear a tip. source identifies the
// request: a repeat returns the record it made.
func (s *Sim) QueueCapture(ctx context.Context, source, merchant string, in CaptureRequest, capped bool) (Queued, error) {
	if in.Final == nil || in.AmountMinor < 1 || in.AmountMinor > maxAmount || !ValidLifecycleID(in.LifecycleID) {
		return Queued{}, fmt.Errorf("%w: lifecycle_id (15 digits), amount_minor (1 to %d) and final are required", ErrInvalid, int64(maxAmount))
	}
	same := func(r db.ClearingRecord) bool {
		return r.LifecycleID == in.LifecycleID && r.Kind == "purchase" && r.AmountMinor == in.AmountMinor && r.Final == *in.Final
	}
	return s.queue(ctx, source, same, func(ctx context.Context, q *db.Queries) (db.InsertClearingRecordParams, error) {
		a, m, limit, err := approved(ctx, q, merchant, in.LifecycleID)
		if err != nil {
			return db.InsertClearingRecordParams{}, err
		}
		t, err := q.LifecycleTotals(ctx, in.LifecycleID)
		if err != nil {
			return db.InsertClearingRecordParams{}, err
		}
		switch {
		case t.Finalized:
			return db.InsertClearingRecordParams{}, fmt.Errorf("%w: a final capture was already queued", ErrInvalidState)
		case capped && t.CapturedMinor+in.AmountMinor > limit:
			return db.InsertClearingRecordParams{}, fmt.Errorf("%w: captures would exceed the authorized amount", ErrAmountExceedsLimit)
		}
		return recordOf(a, m, "purchase", in.AmountMinor, *in.Final), nil
	})
}

// QueueRefund queues a refund record for a lifecycle that has a capture. Refunds may not add up to more than was captured.
func (s *Sim) QueueRefund(ctx context.Context, source, merchant string, in RefundRequest) (Queued, error) {
	if in.AmountMinor < 1 || in.AmountMinor > maxAmount || !ValidLifecycleID(in.LifecycleID) {
		return Queued{}, fmt.Errorf("%w: lifecycle_id (15 digits) and amount_minor (1 to %d) are required", ErrInvalid, int64(maxAmount))
	}
	same := func(r db.ClearingRecord) bool {
		return r.LifecycleID == in.LifecycleID && r.Kind == "refund" && r.AmountMinor == in.AmountMinor
	}
	return s.queue(ctx, source, same, func(ctx context.Context, q *db.Queries) (db.InsertClearingRecordParams, error) {
		a, m, _, err := approved(ctx, q, merchant, in.LifecycleID)
		if err != nil {
			return db.InsertClearingRecordParams{}, err
		}
		t, err := q.LifecycleTotals(ctx, in.LifecycleID)
		if err != nil {
			return db.InsertClearingRecordParams{}, err
		}
		switch {
		case t.CapturedMinor == 0:
			return db.InsertClearingRecordParams{}, fmt.Errorf("%w: nothing has been captured", ErrInvalidState)
		case t.RefundedMinor+in.AmountMinor > t.CapturedMinor:
			return db.InsertClearingRecordParams{}, fmt.Errorf("%w: refunds would exceed the amount captured", ErrAmountExceedsLimit)
		}
		return recordOf(a, m, "refund", in.AmountMinor, false), nil
	})
}

// ForcePost queues a purchase record for a card that was never authorized, on a lifecycle ID of its own.
func (s *Sim) ForcePost(ctx context.Context, source string, in ForcePostRequest) (Queued, error) {
	switch {
	case !digits(in.PAN, 13, 19):
		return Queued{}, fmt.Errorf("%w: pan must be 13 to 19 digits", ErrInvalid)
	case !digits(in.Expiry, 4, 4):
		return Queued{}, fmt.Errorf("%w: expiry must be YYMM", ErrInvalid)
	case in.AmountMinor < 1 || in.AmountMinor > maxAmount:
		return Queued{}, fmt.Errorf("%w: amount_minor must be 1 to %d", ErrInvalid, int64(maxAmount))
	case !digits(in.MCC, 4, 4):
		return Queued{}, fmt.Errorf("%w: mcc must be 4 digits", ErrInvalid)
	case len(in.Merchant) < 1 || len(in.Merchant) > 40 || in.Merchant != strings.TrimSpace(in.Merchant):
		return Queued{}, fmt.Errorf("%w: merchant must be 1 to 40 characters with no leading or trailing space", ErrInvalid)
	}
	same := func(r db.ClearingRecord) bool {
		return r.Pan == in.PAN && r.AmountMinor == in.AmountMinor && r.Mcc == in.MCC && r.Merchant == in.Merchant
	}
	return s.queue(ctx, source, same, func(ctx context.Context, q *db.Queries) (db.InsertClearingRecordParams, error) {
		n, err := q.NextLifecycleID(ctx)
		if err != nil {
			return db.InsertClearingRecordParams{}, err
		}
		return db.InsertClearingRecordParams{
			LifecycleID: fmt.Sprintf("%015d", n), Kind: "purchase", Pan: in.PAN, AmountMinor: in.AmountMinor, Currency: "USD", Final: true,
			Mcc: in.MCC, Merchant: in.Merchant,
		}, nil
	})
}

// queue inserts the record build returns for the open date, in one transaction. The date's row is updated first, which
// serialises it with every other queued record, a merchant's reversal and the cut: a record queued after the cut lands in the next date,
// numbers never repeat, and two requests that would pass a limit together are checked one after the other. A source
// that already made a record returns it and changes nothing, once same confirms the record is for this request: a stale
// claim taken over by another body must not be answered with the first body's record.
func (s *Sim) queue(ctx context.Context, source string, same func(db.ClearingRecord) bool, build func(context.Context, *db.Queries) (db.InsertClearingRecordParams, error)) (Queued, error) {
	if _, err := s.openDate(ctx, s.q); err != nil {
		return Queued{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Queued{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	next, err := q.NextRecordSeq(ctx)
	if err != nil {
		return Queued{}, err
	}
	if made, err := q.GetRecordBySource(ctx, source); err == nil {
		if !same(made) {
			return Queued{}, fmt.Errorf("%w: the key made a record for another request", ErrIdempotencyConflict)
		}
		return Queued{ID: made.ID, BusinessDate: made.BusinessDate, LifecycleID: made.LifecycleID}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Queued{}, err
	}
	p, err := build(ctx, q)
	if err != nil {
		return Queued{}, err
	}
	p.BusinessDate, p.Seq, p.Source, p.Now = next.OpenDate, next.Seq, source, s.clock.Now()
	id, err := q.InsertClearingRecord(ctx, p)
	if err != nil {
		return Queued{}, err
	}
	return Queued{ID: id, BusinessDate: p.BusinessDate, LifecycleID: p.LifecycleID}, tx.Commit(ctx)
}

// approved returns an approved authorization, its merchant and the most it can still be captured for: its amount, or
// the lowest total a partial reversal left. A reversal still on the wire counts as approved. Another merchant's
// authorization is not found.
func approved(ctx context.Context, q *db.Queries, merchant, lifecycleID string) (db.Authorization, db.Merchant, int64, error) {
	a, err := q.GetAuthorization(ctx, lifecycleID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && merchant != "" && a.MerchantID != merchant) {
		return db.Authorization{}, db.Merchant{}, 0, fmt.Errorf("%w: no such authorization", ErrNotFound)
	}
	if err != nil {
		return db.Authorization{}, db.Merchant{}, 0, err
	}
	if a.Status != "answered" || a.ResponseCode == nil || *a.ResponseCode != "00" {
		return db.Authorization{}, db.Merchant{}, 0, fmt.Errorf("%w: the authorization was not approved", ErrInvalidState)
	}
	limit := a.AmountMinor
	totals, err := q.StandingReversals(ctx, lifecycleID)
	if err != nil {
		return db.Authorization{}, db.Merchant{}, 0, err
	}
	for _, total := range totals {
		if total == nil {
			return db.Authorization{}, db.Merchant{}, 0, fmt.Errorf("%w: the authorization has been reversed", ErrInvalidState)
		}
		limit = min(limit, *total)
	}
	m, err := merchantOn(ctx, q, a.MerchantID)
	return a, m, limit, err
}

func recordOf(a db.Authorization, m db.Merchant, kind string, amount int64, final bool) db.InsertClearingRecordParams {
	return db.InsertClearingRecordParams{
		LifecycleID: a.LifecycleID, Kind: kind, Pan: a.Pan, AmountMinor: amount, Currency: currencyCode(a.Currency), Final: final,
		Mcc: m.Mcc, Merchant: m.Name, ApprovalCode: a.ApprovalCode,
	}
}

// currencyCode is the letters for DE49's digits; an approved authorization is always USD, as card-auth declines the rest.
func currencyCode(numeric string) string {
	for code, n := range currencies {
		if n == numeric {
			return code
		}
	}
	return "XXX"
}

// The clearing file is JSON Lines: a header, one line per record, a trailer. The trailer's sha256 is the hash of every
// line before it, each with its newline.
type fileHeader struct {
	Type         string `json:"type"`
	FileID       string `json:"file_id"`
	BusinessDate string `json:"business_date"`
	Version      int    `json:"version"`
}

type fileRecord struct {
	Type             string `json:"type"`
	Seq              int32  `json:"seq"`
	LifecycleID      string `json:"lifecycle_id"`
	Kind             string `json:"kind"`
	PAN              string `json:"pan"`
	AmountMinor      int64  `json:"amount_minor"`
	Currency         string `json:"currency"`
	InterchangeMinor int64  `json:"interchange_minor"`
	Final            bool   `json:"final"`
	MCC              string `json:"mcc"`
	Merchant         string `json:"merchant"`
	ApprovalCode     string `json:"approval_code,omitempty"`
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

func writeLine(buf *bytes.Buffer, v any) error {
	enc := json.NewEncoder(buf) // one value and a newline; HTML escaping would turn a merchant's "&" into \u0026
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// buildFile writes the file for the records, with their interchange already set, and returns it with its trailer. The
// trailer's interchange is the purchases' interchange less the refunds' take-backs, so it is negative on a day whose
// refunds outweigh its purchases.
func buildFile(fileID, date string, records []fileRecord) ([]byte, fileTrailer, error) {
	var buf bytes.Buffer
	if err := writeLine(&buf, fileHeader{Type: "header", FileID: fileID, BusinessDate: date, Version: 1}); err != nil {
		return nil, fileTrailer{}, err
	}
	tr := fileTrailer{Type: "trailer", RecordCount: len(records)}
	for _, r := range records {
		r.Type = "record"
		if err := writeLine(&buf, r); err != nil {
			return nil, fileTrailer{}, err
		}
		if r.Kind == "refund" {
			tr.RefundsMinor += r.AmountMinor
			tr.InterchangeMinor -= r.InterchangeMinor // a refund's interchange is its take-back
		} else {
			tr.PurchasesMinor += r.AmountMinor
			tr.InterchangeMinor += r.InterchangeMinor
		}
	}
	tr.NetMinor = tr.PurchasesMinor - tr.RefundsMinor - tr.InterchangeMinor
	sum := sha256.Sum256(buf.Bytes())
	tr.SHA256 = hex.EncodeToString(sum[:])
	if err := writeLine(&buf, tr); err != nil {
		return nil, fileTrailer{}, err
	}
	return buf.Bytes(), tr, nil
}

// Closed is the reply to a close: the date that was cut and what its file holds.
type Closed struct {
	BusinessDate string `json:"business_date"`
	RecordCount  int    `json:"record_count"`
	NetMinor     int64  `json:"net_minor"`
}

func closedOf(f db.ClearingFile) Closed {
	return Closed{BusinessDate: f.BusinessDate.Format(dateLayout), RecordCount: int(f.RecordCount), NetMinor: f.NetMinor}
}

// CloseDay cuts the open date's file, computes interchange and opens the next date. With expected set it answers for
// that date: the open date is cut, an earlier one returns its stored file's totals and changes nothing, a later one is
// ErrDateNotOpen. So a retry under a new key after a lost reply cannot close the next day by mistake. source identifies the
// request: a repeat of one that cut a file returns that file's totals.
func (s *Sim) CloseDay(ctx context.Context, source string, expected *time.Time) (Closed, error) {
	if _, err := s.openDate(ctx, s.q); err != nil {
		return Closed{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Closed{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	row, err := q.LockBusinessDate(ctx)
	if err != nil {
		return Closed{}, err
	}
	if made, err := q.GetClearingFileBySource(ctx, source); err == nil {
		if expected != nil && !made.BusinessDate.Equal(*expected) {
			return Closed{}, fmt.Errorf("%w: the key cut the file of another date", ErrIdempotencyConflict)
		}
		return closedOf(made), nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Closed{}, err
	}
	if expected != nil {
		switch {
		case expected.After(row.OpenDate):
			return Closed{}, fmt.Errorf("%w: %s is after the open date %s", ErrDateNotOpen, expected.Format(dateLayout), row.OpenDate.Format(dateLayout))
		case expected.Before(row.OpenDate):
			f, err := q.GetClearingFile(ctx, *expected)
			if errors.Is(err, pgx.ErrNoRows) {
				return Closed{}, fmt.Errorf("%w: no clearing file for %s", ErrNotFound, expected.Format(dateLayout))
			}
			return closedOf(f), err
		}
	}
	records, err := q.ListRecordsForDate(ctx, row.OpenDate)
	if err != nil {
		return Closed{}, err
	}
	prior, err := q.PriorLifecycleInterchange(ctx, row.OpenDate)
	if err != nil {
		return Closed{}, err
	}
	lifecycles := make(map[string]*lifecycleInterchange, len(prior))
	for _, p := range prior {
		lifecycles[p.LifecycleID] = &lifecycleInterchange{captured: p.CapturedMinor, earned: p.EarnedMinor, refunded: p.RefundedMinor, takenBack: p.TakenBackMinor}
	}
	mode := s.Interchange()
	lines := make([]fileRecord, len(records))
	set := db.SetRecordInterchangeParams{Ids: make([]int64, 0, len(records)), Fees: make([]int64, 0, len(records))}
	for i, r := range records {
		// Same-day records count from here in seq order: their fees are not stored until the write below.
		l := lifecycles[r.LifecycleID]
		if l == nil {
			l = &lifecycleInterchange{}
			lifecycles[r.LifecycleID] = l
		}
		var fee int64
		if r.Kind == "refund" {
			fee = l.refund(r.AmountMinor)
		} else {
			fee = purchaseInterchange(mode, r.AmountMinor, r.Mcc, r.Presence, r.Pan)
			l.capture(r.AmountMinor, fee)
		}
		set.Ids = append(set.Ids, r.ID)
		set.Fees = append(set.Fees, fee)
		lines[i] = fileRecord{
			Seq: r.Seq, LifecycleID: r.LifecycleID, Kind: r.Kind, PAN: r.Pan, AmountMinor: r.AmountMinor, Currency: r.Currency,
			InterchangeMinor: fee, Final: r.Final, MCC: r.Mcc, Merchant: r.Merchant,
		}
		if r.ApprovalCode != nil {
			lines[i].ApprovalCode = *r.ApprovalCode
		}
	}
	stored, err := q.SetRecordInterchange(ctx, set)
	if err != nil {
		return Closed{}, err
	}
	if stored != int64(len(records)) {
		return Closed{}, fmt.Errorf("stored the interchange of %d of the %d records cut: a record was already priced", stored, len(records))
	}
	fileID, err := uuid.NewV7()
	if err != nil {
		return Closed{}, err
	}
	date := row.OpenDate.Format(dateLayout)
	b, tr, err := buildFile(fileID.String(), date, lines)
	if err != nil {
		return Closed{}, err
	}
	if err := q.InsertClearingFile(ctx, db.InsertClearingFileParams{
		BusinessDate: row.OpenDate, Source: source, Bytes: b, Sha256: tr.SHA256, RecordCount: int32(tr.RecordCount), //nolint:gosec // bounded by the table
		PurchasesMinor: tr.PurchasesMinor, RefundsMinor: tr.RefundsMinor, InterchangeMinor: tr.InterchangeMinor, NetMinor: tr.NetMinor,
		Now: s.clock.Now(),
	}); err != nil {
		return Closed{}, err
	}
	if err := q.AdvanceBusinessDate(ctx); err != nil {
		return Closed{}, err
	}
	return Closed{BusinessDate: date, RecordCount: tr.RecordCount, NetMinor: tr.NetMinor}, tx.Commit(ctx)
}

// ClearingFile returns the file cut for a date, as the faults that are on corrupt it. What is stored is never changed,
// so the file served after a fault is switched off is the correct one.
func (s *Sim) ClearingFile(ctx context.Context, date time.Time) ([]byte, error) {
	f, err := s.q.GetClearingFile(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: no clearing file for %s", ErrNotFound, date.Format(dateLayout))
	}
	if err != nil {
		return nil, err
	}
	return corrupt(f.Bytes, s.Faults())
}

// corrupt applies the faults to a file's trailer. A bad control total changes the totals and leaves the hash alone,
// which covers only the lines before the trailer; a bad checksum changes the hash.
func corrupt(file []byte, f Faults) ([]byte, error) {
	if !f.BadControlTotal && !f.BadChecksum {
		return file, nil
	}
	start := bytes.LastIndexByte(bytes.TrimSuffix(file, []byte("\n")), '\n') + 1
	var tr fileTrailer
	if err := json.Unmarshal(file[start:], &tr); err != nil {
		return nil, fmt.Errorf("stored file has no trailer: %w", err)
	}
	if f.BadControlTotal {
		tr.PurchasesMinor++
		tr.NetMinor++
	}
	if f.BadChecksum {
		tr.SHA256 = flipFirst(tr.SHA256)
	}
	var buf bytes.Buffer
	buf.Write(file[:start])
	if err := writeLine(&buf, tr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Settlement is the network's own check that a closed day was paid.
type Settlement struct {
	BusinessDate string `json:"business_date"`
	Settled      bool   `json:"settled"`
	NetMinor     int64  `json:"net_minor"`
	TxHash       string `json:"tx_hash"`
}

// Settlement says whether the wallet has received the day's net, as the watcher recorded it. The net is the file's, never
// the advice's offset. ErrNotFound for a date never closed.
func (s *Sim) Settlement(ctx context.Context, date time.Time) (Settlement, error) {
	row, err := s.q.GetSettlementStatus(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settlement{}, fmt.Errorf("%w: %s was never closed", ErrNotFound, date.Format(dateLayout))
	}
	if err != nil {
		return Settlement{}, err
	}
	return Settlement{BusinessDate: date.Format(dateLayout), Settled: row.TxHash != "", NetMinor: row.NetMinor, TxHash: row.TxHash}, nil
}

func flipFirst(hash string) string {
	if hash[0] == '0' {
		return "1" + hash[1:]
	}
	return "0" + hash[1:]
}

// Advice is what the network says Drizzle owes for a closed day, and where to pay it.
type Advice struct {
	BusinessDate      string `json:"business_date"`
	NetMinor          int64  `json:"net_minor"`
	Currency          string `json:"currency"`
	Asset             string `json:"asset"`
	ChainID           int64  `json:"chain_id"`
	SettlementAddress string `json:"settlement_address"`
}

// SettlementAdvice returns the advice for a closed date: its file's net plus the advice offset fault, and the chain and
// wallet from the options.
func (s *Sim) SettlementAdvice(ctx context.Context, date time.Time) (Advice, error) {
	f, err := s.q.GetClearingFile(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return Advice{}, fmt.Errorf("%w: no settlement advice for %s", ErrNotFound, date.Format(dateLayout))
	}
	if err != nil {
		return Advice{}, err
	}
	return Advice{
		BusinessDate: date.Format(dateLayout), NetMinor: f.NetMinor + s.Faults().AdviceOffsetMinor, Currency: "USD", Asset: "USDC",
		ChainID: s.opts.ChainID, SettlementAddress: s.opts.SettlementAddress,
	}, nil
}
