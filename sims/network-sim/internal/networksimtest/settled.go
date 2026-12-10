package networksimtest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
)

// Record is one clearing record of a closed day.
type Record struct {
	// Merchant is the merchant whose authorization the record clears; empty for a force post, which has none.
	Merchant    string
	LifecycleID string // 15 digits
	Kind        string // purchase or refund
	AmountMinor int64
	// InterchangeMinor is the purchase's fee or the refund's take-back, as the cut stores it.
	InterchangeMinor int64
}

// CloseDay stores date (YYYY-MM-DD) as the cut leaves it, as the table owner: an authorization for each merchant
// record's lifecycle unless it has one, the records in order with their interchange, and the clearing file. The day is
// not settled.
func CloseDay(t *testing.T, d *DB, date string, records ...Record) {
	t.Helper()
	ctx := context.Background()
	var purchases, refunds, interchange int64
	for i, r := range records {
		if r.Merchant != "" {
			if _, err := d.Owner.Exec(ctx, `insert into authorizations (lifecycle_id, pan, expiry, merchant_id, amount_minor, currency,
				auth_type, acquirer_id, stan, transmitted_at, business_date, status, response_code, approval_code, created_at, updated_at)
				values ($1, '4000000000000002', '2912', $2, $3, '840', 'FIN', '100001', '000001', '1205103015', $4::date, 'answered', '00', 'APPR01', now(), now())
				on conflict (lifecycle_id) do nothing`, r.LifecycleID, r.Merchant, r.AmountMinor, date); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Owner.Exec(ctx, `insert into clearing_records (business_date, seq, source, lifecycle_id, kind, pan, amount_minor,
			currency, final, mcc, merchant, interchange_minor, created_at)
			values ($1::date, $2, $7, $3, $4, '4000000000000002', $5, 'USD', true, '5651', 'TEST MERCHANT', $6, now())`,
			date, i+1, r.LifecycleID, r.Kind, r.AmountMinor, r.InterchangeMinor, fmt.Sprintf("test:%s:%d", date, i+1)); err != nil {
			t.Fatal(err)
		}
		if r.Kind == "refund" {
			refunds += r.AmountMinor
			interchange -= r.InterchangeMinor
		} else {
			purchases += r.AmountMinor
			interchange += r.InterchangeMinor
		}
	}
	if _, err := d.Owner.Exec(ctx, `insert into clearing_files
		(business_date, source, bytes, sha256, record_count, purchases_minor, refunds_minor, interchange_minor, net_minor, created_at)
		values ($1::date, $1, '\x00', repeat('0', 64), $2, $3, $4, $5, $6, now())`,
		date, len(records), purchases, refunds, interchange, purchases-refunds-interchange); err != nil {
		t.Fatal(err)
	}
}

// SettleDay is CloseDay plus the settlement the watcher stores when the day's net arrives, inserted directly so no
// watcher has to see a transfer.
func SettleDay(t *testing.T, d *DB, date string, records ...Record) {
	t.Helper()
	CloseDay(t, d, date, records...)
	if _, err := d.Owner.Exec(context.Background(), `insert into settlements (tx_hash, log_index, block_number, amount_base, business_date, created_at)
		select $2, 0, 1, greatest(net_minor, 0) * 10000, business_date, now() from clearing_files where business_date = $1::date`,
		date, fmt.Sprintf("0x%x", sha256.Sum256([]byte(date)))); err != nil {
		t.Fatal(err)
	}
}
