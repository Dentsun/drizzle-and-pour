package sim

import (
	"fmt"
	"strconv"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

// authMessage builds the 0100 for a stored authorization. It reads nothing but the row and the merchant, so a
// retransmission is the same message byte for byte: card-auth treats a new DE7 or STAN as a new message. DE15 is the
// business date the row was stored under, never the current one.
func authMessage(a db.Authorization, m db.Merchant) (*moov.Message, error) {
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0100")
	fields := map[int]string{
		2: a.Pan, 3: "000000", 4: strconv.FormatInt(a.AmountMinor, 10), 7: a.TransmittedAt, 11: a.Stan, 14: a.Expiry, 15: a.BusinessDate.Format("0102"),
		18: m.Mcc, 22: a.Presence, 32: a.AcquirerID, 37: retrievalReference(a.Stan), 41: terminalID, 42: m.MerchantID, 43: m.Name,
		48: a.AuthType, 49: a.Currency, 62: a.LifecycleID,
	}
	return fill(msg, fields)
}

// request is the 0100 to send for a stored authorization: the bytes a token spend stored with it, so a resend repeats
// exactly what was sent, or else the message built from the row.
func request(a db.Authorization, m db.Merchant) (*moov.Message, error) {
	if a.Request != nil {
		return iso8583.Unpack(a.Request)
	}
	return authMessage(a, m)
}

// reversalMessage builds the 0400 for a stored reversal. DE90 names the 0100 it undoes. DE95 is set only for a partial
// reversal; without it card-auth releases the whole hold.
func reversalMessage(a db.Authorization, m db.Merchant, r db.Reversal) (*moov.Message, error) {
	de90, err := iso8583.OriginalData("0100", a.Stan, a.TransmittedAt, a.AcquirerID)
	if err != nil {
		return nil, err
	}
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0400")
	fields := map[int]string{
		3: "000000", 4: strconv.FormatInt(a.AmountMinor, 10), 7: r.TransmittedAt, 11: r.Stan, 18: m.Mcc, 32: a.AcquirerID,
		37: retrievalReference(a.Stan), 41: terminalID, 42: m.MerchantID, 43: m.Name, 49: a.Currency, 62: a.LifecycleID, 90: de90,
	}
	if _, err := fill(msg, fields); err != nil {
		return nil, err
	}
	if r.NewTotalMinor != nil {
		if err := iso8583.SetNewTotal(msg, *r.NewTotalMinor); err != nil {
			return nil, err
		}
	}
	return msg, nil
}

const terminalID = "TERM0001"

// retrievalReference is DE37, 12 characters, from the original STAN so a reversal repeats the original's.
func retrievalReference(stan string) string { return fmt.Sprintf("%012s", stan) }

func fill(msg *moov.Message, fields map[int]string) (*moov.Message, error) {
	for de, v := range fields {
		if err := msg.Field(de, v); err != nil {
			// The cause is dropped: for DE2 it could carry the card number.
			return nil, fmt.Errorf("DE%d cannot be set", de)
		}
	}
	return msg, nil
}
