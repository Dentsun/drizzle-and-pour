package server

import (
	"context"
	"slices"

	"github.com/google/uuid"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// referenceText reads one string key of a ledger transaction's reference.
func referenceText(tx *ledgerv1.Transaction, key string) string {
	return tx.GetReference().GetFields()[key].GetStringValue()
}

// referencedSubaccount is the sub-account a move named in its reference (the ledger keeps the old key, agent_id; ADR 0077).
func referencedSubaccount(tx *ledgerv1.Transaction) *uuid.UUID {
	id, err := uuid.Parse(referenceText(tx, "agent_id"))
	if err != nil {
		return nil
	}
	return &id
}

// addMerchantNames sets merchant_name on the page's holds and transactions whose lifecycle has a label from a card event
// (ADR 0096). One query covers the page. txs and holds are the ledger rows the page was built from, in the same order.
func (s *Server) addMerchantNames(ctx context.Context, page *api.ActivityPage, txs []*ledgerv1.Transaction, holds []*ledgerv1.Hold) *refusal {
	var ids []string
	for _, tx := range txs {
		if id := referenceText(tx, "lifecycle_id"); id != "" {
			ids = append(ids, id)
		}
	}
	for _, h := range holds {
		ids = append(ids, h.GetLifecycleId())
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	rows, err := db.New(s.pool).LabelsForLifecycles(ctx, slices.Compact(ids))
	if err != nil {
		return internalFailure("read merchant labels", err)
	}
	names := make(map[string]string, len(rows))
	for _, r := range rows {
		if r.MerchantName != "" {
			names[r.LifecycleID] = r.MerchantName
		}
	}
	name := func(lifecycle string) *string {
		if n, ok := names[lifecycle]; ok {
			return &n
		}
		return nil
	}
	for i, tx := range txs {
		page.Transactions[i].MerchantName = name(referenceText(tx, "lifecycle_id"))
	}
	for i, h := range holds {
		page.Holds[i].MerchantName = name(h.GetLifecycleId())
	}
	return nil
}
