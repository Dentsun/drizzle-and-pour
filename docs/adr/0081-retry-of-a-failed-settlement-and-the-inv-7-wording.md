---
status: accepted
---

# Retry of a failed settlement, and the INV-7 wording

## Context

Decided by Denton, 2026-12-07. Amends ADR 0074, which said a retry after the transfer step never makes a second intent.

Before this change, a settlement transfer that reverted (`failed`) blocked the day with `transfer_failed`. `ResumeDay` then waited on the same intent key, which had already failed, so the day blocked again. No path created a new intent for the day. A day with a reverted settlement could only be paid by a transfer made outside the system.

The invariant that limits settlement says there is one settlement transfer per business day. A reverted transfer paid nothing, so a second intent is safe once the first is known to have failed. The invariant has to say "confirmed" for that to hold.

## Considered Options

- **Keep one intent per day, and pay a failed day by hand:** rejected. The money moves outside the ledger and outside its checks, and INV-7 can no longer be checked from the system.
- **Resume with the same key:** rejected. The key already names the failed intent, so the transfer step returns that row and sends nothing.
- **An operator action that starts a new intent under a numbered key, allowed only after a failed or cancelled attempt (chosen):** the new intent is a new transfer with its own nonce, the first attempt's key does not change, and the check that refuses a retry runs in the same transaction that creates the intent.
- **Keep INV-7 as written and accept a second settlement after a retry:** rejected. The invariant would be false.

## Decision

- Pour's ops gRPC gets `RetrySettlement`. It starts intent `settlement:<date>:<n>`, where `n` is one more than the number of intents already made for that date, so the first retry is `n = 2`. Its request key is `retry:<date>:<n>`.
- `RetrySettlement` is allowed only when the batch's current transfer is `failed` or `cancelled`. It is refused with `FAILED_PRECONDITION` when the transfer is `unverified` or not yet terminal.
- The first attempt keeps the key `settlement:<date>`, so existing keys and tests stay valid.
- The batch stores its current intent key in `transfer_intent_key`. Recon's settlement check and `SendSettlement`'s key validation read that column and never rebuild the key from the date.
- `failed` and `cancelled` both mean that no settlement transfer for the earlier intent can still confirm. `failed` is a mined, reverted transaction. `cancelled` is a nonce used up by a cancel transaction.
- AGENTS.md's INV-7 reads: "There is at most one on-chain transfer per transfer intent, and at most one confirmed settlement transfer per business day." The per-intent part is enforced by the transfer; the per-day part counts only confirmed transfers.

## Consequences

- A business day can have several settlement intents, each with its own transfer row and nonce. Only one of them can be confirmed.
- A retry pays the same amount as the first attempt: a settlement transfer is exactly the batch's net, in base units.
- Pour and recon read the batch's intent key, so every reader of the settlement check changes in the same change.
- `RetrySettlement` is a mutating endpoint, so it has duplicate and concurrent tests.
- The sprint-3 INV-7 tests stay as they are. New tests cover a retry beside them.
