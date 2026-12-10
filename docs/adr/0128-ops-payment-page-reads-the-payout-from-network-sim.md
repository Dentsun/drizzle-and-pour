---
status: accepted
---

# Ops payment page: where the payout and the hold come from

## Context

The ops timeline lists card payments with five stage chips. An operator who wants to follow one payment's money needs a page per payment that names each hop in order with its amount, its time and, where there is one, its transaction: authorized, captured, cleared, settled to the network, paid out to the merchant, reconciled. Every hop but one is already readable by the dashboard's ops clients: the hold from the ledger, the clearing records and the day's batch (net and settlement hash) from pour, the reconciliation from recon. The merchant payout (ADR 0127) lives only in network-sim's database. It is listed by `GET /v1/acquirer/payouts`, which needs the merchant's own key and shows that merchant's payouts only.

It was decided in the sprint round that the page exists, that its hops come from the services that own them and that ops auth does not change. What was left was how the dashboard reads the payout, and how it finds one payment's hold.

## Considered Options

1. **How the dashboard reads the payout.**
   - (a) The acquirer route with a merchant key. Rejected: the dashboard would hold every merchant's secret, and it would still not know which merchant a payment belongs to, because neither the hold nor the clearing record names the merchant. It would also pull a change into the acquirer contract, which Shop3 keeps a copy of.
   - (b) Add the payout to a pour ops read (`GetBatch`, or a new RPC that calls network-sim). Rejected: pour does not own payouts, it would have to call network-sim for a read it never needs, and folding it into `GetBatch` would make the staleness check of every day button depend on network-sim being up. A new RPC adds a proto, a generated client, a service method and a fake for one lookup.
   - (c) Add the payout to a recon read. Rejected: recon compares the ledger to the chain and the bank, and the payout is outside that comparison.
   - (d) A read on network-sim's control API by lifecycle ID, called by the dashboard over HTTP. Chosen. The control API already serves the operator's reads (the settlement, the clearing file), takes no merchant key and is gated at the hosted edge. It finds the merchant itself from the payment's authorization, which is what the dashboard cannot do.
2. **How the page finds one payment's hold.**
   - (a) Page `ListHolds` until the lifecycle ID turns up. Rejected: an old payment would be a 404 once it is past the pages read, and a partial list must never answer a question about one payment.
   - (b) A new `GetHold` RPC. Rejected: one more method for what the existing read can say with one more optional filter.
   - (c) An optional `lifecycle_id` on `ListHoldsRequest`, answered from the query that already finds a hold by lifecycle. Chosen. A request that combines it with `account_id`, `status` or `page_token` is refused, so no caller reads it as a filter on a page.
3. **What a hop says about amounts.**
   - (a) Apportion the day's net and the merchant's payout to the payment. Rejected: the day's settlement and the payout are single transfers for the whole day and the whole merchant, and a per-payment figure would be invented.
   - (b) Show the figure as it is and say what it covers. Chosen.

## Decision

- **Route.** `GET /ops/timeline/{lifecycle}`, behind the same ops basic auth as every `/ops` route. The timeline's lifecycle ID links to it. An ID that is not 1 to 64 letters, digits, `_` or `-` is a 404 before any service is called; so is an ID with no hold.
- **Hops.** Authorized (the hold's authorized amount, its creation time; a note when the hold was reversed or expired) and Captured (the captured amount, the hold's last change; pending until captured). Then, for each business date the payment has a posted clearing record on, in date order: a Cleared hop per purchase record or a Refunded hop per refund record (amount, date), then that date's Settled to the network (pour's batch: the day's net, its time and settlement transaction; done once the day is `settled`), Paid out to the merchant (network-sim's payout of that date: its amount, address, time and transfer; done only when `confirmed`) and Reconciled (the same rule as the timeline). A payment that has not cleared shows those four as pending. A refund on a later day therefore gets its own settlement and payout hops.
- **Honest figures.** The Settled and Paid out hops say the amount is the whole day's net, or the merchant's payout for the whole day, not this payment's share. A payout that is `pending` (signed, not broadcast), `sent`, `reverted`, `no_address` or `nothing_due` shows its status in words and is not done.
- **Times.** The clearing record, the recon run and the acquirer payout shape carry no time, so Cleared and Reconciled show the business date. Settled shows the batch's last change and Paid out the payout's last change, which network-sim now reports as `updated_at`.
- **The payout read.** `GET /v1/payouts?lifecycle_id=<15 digits>` on network-sim's control API: the payouts, with merchant, date, status, currency, amount, address, transfer hash (hidden while `pending`, as on the acquirer route) and `updated_at`, of every day the payment has a clearing record for its authorization's merchant. Not in the acquirer contract. The dashboard calls it over HTTP at `DRIZZLE_DASHBOARD_NETWORK_SIM_URL` (default `http://127.0.0.1:8091`; Compose and the cluster set `http://network-sim:8091`), once per page and only for a day that has settled. If network-sim does not answer, only the Paid out hop says so; the page still shows the rest.
- **Hash links.** Both transaction hashes (settlement and payout) are linked through `DRIZZLE_DASHBOARD_EXPLORER_URL` only when it is set and the hash is 32 bytes of hex, as the days page does; otherwise they are text.

## Consequences

- The dashboard now calls network-sim, which adds an arrow to the system overview. Nothing else in the dashboard reads network-sim.
- The control API serves payout data (merchant, amounts, address) to anyone who can reach it. It already serves the settlement and the clearing file; on the hosted deployment the edge puts all of it behind the control credentials, and inside a cluster any pod can reach it, as with the rest of the control API. A local stack is open by design.
- A payout row that is `nothing_due` (for example a refund-only day) shows that status; it is never shown as paid.
- The ledger gains a read filter, which is additive: callers that do not set `lifecycle_id` see no change.
- Tests: `TestListHolds_ByLifecycle_OneHoldOrNoneAndRefusesOtherFilters` (ledger), `TestLifecyclePayouts_*` (network-sim), `TestNetworkSim_PayoutsOf_*` and the `TestPayment_*` tests (a settled, an uncleared, a reversed and a refunded payment, the payout states, network-sim down or not connected, hash links, 404 for an unknown or malformed ID with no service called, ops auth), and the Playwright spec in `test/ui/tests/ops.spec.ts` that opens a payment from the timeline.
