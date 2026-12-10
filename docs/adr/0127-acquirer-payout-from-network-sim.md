---
status: accepted
---

# Acquirer payout: network-sim pays each merchant after the day settles

## Context

network-sim plays the acquirer, but until now the money stopped at its settlement wallet: Drizzle paid a closed day's net there ([ADR 0069](0069-chain-per-environment.md)) and no merchant was ever paid. An outside merchant (Shop3) wants to see each card order settled, with the date, the amount and the transfer that paid it.

These choices were made in the sprint's decision round and are not reopened here:

- network-sim pays each merchant its share in USDC from its settlement wallet, after it confirms the day's issuer settlement itself.
- The acquirer fee is 0.50% of captures, rounded down to the cent.
- One payout per merchant per day, key `payout:<merchant>:<date>`.
- The wallet signs with a published Anvil development key from configuration, local only.
- Each merchant's address comes from a registry next to the merchant keys.
- `GET /v1/acquirer/payouts` uses merchant key auth, like the other acquirer routes.
- No new dependency: `go-ethereum` is already in the module.

What was left was how to attribute records, when the payer runs, how it never pays twice, and the configuration.

## Considered Options

1. **Who a record belongs to.**
   - (a) `clearing_records.merchant`. Rejected: it holds the merchant's name, as DE43 carries it, not the ID.
   - (b) The record's authorization, `authorizations.merchant_id`, joined on the lifecycle ID. Chosen.
2. **When the payer runs.**
   - (a) Inside the watcher's poll transaction. Rejected: chain calls under the scan cursor's lock, and one failure would stop the other.
   - (b) Its own loop with its own redaction. Rejected: a copy of the watcher's loop and of its RPC URL redaction.
   - (c) As a step the watcher runs right after each poll, with its own timeout and the same redaction. Chosen.
3. **How a payout is never paid twice.**
   - (a) Store a pending row, then sign and send, then store the hash. Rejected: a crash between the send and the hash leaves a row with no hash, and it cannot tell "never sent" from "sent".
   - (b) Look up the wallet's transfers on chain before each send. Rejected: a lookup cannot see a transfer still in the pool, and it trusts amounts, not keys.
   - (c) Sign first and store the signed bytes, nonce and hash in the same transaction as the row; broadcast only after the commit. Chosen.
4. **The signing key's default.**
   - (a) The dev key as the Go default. Rejected: the hosted chain overlay sets a different settlement address from a secret, so a defaulted key would fail the address check there and stop network-sim. It would also put a key in Go source.
   - (b) Empty in Go (payouts off), the dev key set by Compose. Chosen.
5. **Fees.**
   - (a) Fee bumping and replacing a stuck transfer. Rejected: a replacement is a second signature for the same key, and Anvil never needs it.
   - (b) Fixed at signing: tip as suggested, fee cap twice the base fee plus the tip, gas 100,000. Chosen.

## Decision

- **Attribution and amounts.** Per merchant and settled date, captures are the purchases' amounts, refunds the refunds' amounts, and interchange the purchases' stored interchange less the refunds' stored take-backs (a NULL counts 0). The fee is `captures / 200` (integer division; captures are never negative, so it rounds down). The payout is `captures - refunds - interchange - fee`. The `payouts` table checks both formulas. A force post has no authorization, so it pays no merchant and its amount stays in the wallet.
- **Statuses**, a closed set: a payout of zero or less is `nothing_due`; otherwise a merchant with no address is `no_address`; otherwise a signed transfer, `pending`. It moves to `sent` once the node has it, then `confirmed` or `reverted` once its own receipt is 10 blocks deep. `reverted`, `no_address` and `nothing_due` are final and never paid again.
- **When.** `watcher.Run` takes optional steps it runs after each poll, each with its own timeout, each error logged through the same RPC URL redaction. `main` passes the payer's tick when a settlement key is set and logs that payouts are off when it is not.
- **Store before send.** In one transaction under `pg_advisory_xact_lock(hashtextextended('network-sim:payouts', 0))`, which every network-sim process shares: list the settled (merchant, date) pairs with no payout; for each sendable one, take the nonce (the higher of the wallet's pending nonce and the last stored nonce plus one, then one more per transfer), sign an EIP-1559 `transfer` to the merchant, and insert the row with the amounts, the address, the nonce, the hash and the raw signed bytes. Commit. Only then is anything broadcast, so every `pending` row already holds its hash and bytes. A stored key is never signed again (INV-7): a restart rebroadcasts the identical bytes, which the chain can include at most once.
- **Advancing an open row**, in nonce order: the receipt of the row's own hash, 10 blocks deep, finishes it; a shallower one only marks it `sent`. With no receipt, a hash the node knows is `sent`; an unknown one is rebroadcast from the stored bytes. A send error is never read as sent: after one, the row's own hash is looked up once more (two payers may send the same bytes at once and one hears "already known"), and if it is still unknown the error is returned and the row waits for the next tick.
- **Configuration.** `DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY` is 64 hex digits, `0x` optional, and must derive `DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS`; no error repeats it. The published Anvil account-4 key is refused on any chain but 31337. Compose sets it with the dash form, so an empty variable turns payouts off instead of falling back; the hosted Compose fallback sets it empty, and the cluster sets no key. `DRIZZLE_NETWORK_SIM_MERCHANT_PAYOUTS` (`ID=0xaddress,...`, default Shop3's shop wallet) refuses a repeated merchant, a malformed or zero address and the settlement wallet, which the watcher would read as an incoming payment. `DRIZZLE_NETWORK_SIM_CRASH_POINT=after_payout_store` exits once after a store and before the broadcast, for chaos tests.
- **The route.** `GET /v1/acquirer/payouts?from=&to=` lists the key's merchant's payouts over at most 31 days, by date, with the lifecycle IDs of each day's captures and refunds (a lifecycle captured twice in a day is listed once). A pending payout shows no hash, because its bytes may not be broadcast yet. `drizzlectl payouts` reads it with the outside shop's key.

## Consequences

- Each merchant with an address gets one transfer per settled day, and the merchant can match it to its orders by lifecycle ID. Shop3 keeps a copy of the acquirer contract, so it has to copy this change.
- A day whose net is zero or less never settles (the watcher never matches a zero net), so no merchant is paid for it, even one with a positive share.
- Merchants are not netted against each other. When one merchant's share is negative, the others' payouts can add up to more than the day's net, and a transfer the wallet cannot cover reverts and stays `reverted`.
- A merchant that gains an address later keeps its `no_address` rows; there is no re-pay and no operator retry.
- Someone else spending the wallet's nonce (a developer with `cast`) leaves a stored payout that can never mine. It stays `sent`, each tick logs the failed rebroadcast, and it is settled by hand. Fees are fixed at signing, so on a public chain a stuck transfer would need fee bumping, which this does not do.
- A payout is final 10 blocks deep and its receipt's block hash is not re-checked: fine on Anvil, not on a public chain.
- The chain is now written to as well as read, so the settlement wallet's nonce moves in Compose.
- Tests: `TestCompute_Table`, the `TestLoad_SettlementKey*`, `TestLoad_MerchantPayouts*` and `TestLoad_CrashPointOffUnlessConfigured` config tests, the `TestPayer_*` tests on a private Anvil (one confirmed transfer, double tick, a crash before and after the broadcast, concurrent ticks, the after-store hook, `no_address`, `nothing_due`, `reverted`, force posts), `TestWatcher_RunCallsEachThenStepAfterAPoll`, the `TestAcquirerPayouts_*` route tests and the two payout contract tests.
