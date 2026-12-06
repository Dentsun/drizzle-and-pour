---
status: accepted
---

# pour posts each clearing record once

## Context

ADR 0064 leaves an accepted clearing file with its records stored as `pending`. Step 3 of `DailyClose` has to post each one to the ledger exactly once (INV-5, INV-6), even across reruns, a worker crash mid-file, a ledger reply lost after the ledger committed, and a timed-out attempt that overlaps its retry. It also has to deal with a card nobody knows, and it has to turn the ledger's answer into the exceptions an operator sees.

`pour` reaches policy and the ledger only through their `gen/` clients. Policy's `ResolveCard` returns the card's account ID and its ledger account ID: for an agent card these differ, and only the second is the account its holds were placed on. A purchase goes through `CaptureHold`, which works with the ledger account ID. A refund goes through `PostTransaction`, which posts by account code. The ledger's match kinds are `MATCHED`, `LATE` and `FORCE_POST`, and there is no over-capture kind.

## Considered Options

**Where a refund's account code comes from**
- **Read it from the ledger with `GetBalance` by the ledger account ID:** chosen. Account codes never change, so a replay is unaffected, and nothing outside `pour` changes.
- **Add `ledger_account_code` to `ResolveCardResponse`:** rejected. It changes a proto and policy, and policy would have to rebuild accounts-api's code rule.
- **`"customer:" + account_id`:** rejected. For an agent card that credits the main account instead of the agent's sub-account.

**Refund entries**
- **Always two: debit `network_payable`, credit the customer, both for the amount:** chosen. ADR 0063 makes `ValidateFile` reject a refund that carries interchange, so an `interchange_revenue` leg could never run or be tested. If refunds ever carry interchange, that change starts at ADR 0063.
- **Write the `interchange_revenue` leg now:** rejected. Dead code.

**How an over-capture is recognised**
- **From the reply: `LATE` with the returned hold `captured` is `over_capture`, any other `LATE` is `late_clearing`:** chosen. Captured, expired and reversed are final hold states and the ledger returns the hold as it is now, so a replay gives the same answer.
- **Captured amount above authorized:** rejected. Every tip would be flagged, and a tip is normal.
- **A new ledger match kind:** rejected. It changes the ledger for something `pour` can derive.

**Test fakes**
- **Fakes in `services/pour/internal/pourtest` that implement the generated client interfaces and script replies:** chosen. No gRPC server, no balances and no funds check; a key replays its first reply.
- **Share `accountstest.FakeLedger`:** rejected for now. It is internal to accounts-api, keeps balances and refuses a debit beyond available funds, so a refund from `network_payable` would fail. Sharing it means moving it to `platform/` with a funds-check switch and `CaptureHold` scripting, a separate change.

## Decision

1. **Activity:** `PostRecords(ctx, FileRef) error`. `FileRef` carries the business date that posting needs for the ledger, the events and the batch. Temporal history holds IDs only.
2. **Workflow:** `DailyClose` runs `PostRecords` after `ValidateFile`, with the same options as the other steps (1-minute start-to-close timeout, unlimited retries). Each record commits on its own, so an attempt cut off by the timeout leaves the rest `pending` for the retry. There is no heartbeat.
3. **Per record, in `seq` order:** read every pending record into memory first (a cursor held across a record's transaction would need a second connection). Then for each one: `ResolveCard`, the ledger call outside any database transaction, and one local transaction holding a conditional update (`where id = @id and status = 'pending'`). Only when that update changed a row does the transaction insert the events (and for an unknown card, block the batch). No row means another attempt settled the record first: roll back and publish nothing.
4. **Ledger key:** `clr:<file_id>:<seq>` for every call, with `file_id` being `pour`'s `clearing_files.id`. The ledger replays a repeated key, so a lost reply or an overlap posts once.
5. **Purchase:** `CaptureHold{key, lifecycle_id, account_id: ResolveCard.ledger_account_id, amount in USD, interchange_minor, final, business_date: the file's date}`. The account is never `ResolveCard.account_id`.
6. **Refund:** `GetBalance` by the ledger account ID for its code, then `PostTransaction{key, type refund, business_date, entries: debit network_payable, credit the customer code, reference {lifecycle_id, clearing_record_id}}`.
7. **Exceptions from the reply:** `MATCHED` raises none (including a tip), `FORCE_POST` raises `force_post`, `LATE` with a captured hold raises `over_capture`, and any other `LATE` raises `late_clearing`. Stored `match_kind` values are `matched`, `late` and `force_post`.
8. **Record states:** a posted purchase is `posted` with its `match_kind` and `ledger_tx_id`; a posted refund is `posted` with `match_kind` NULL; an unknown card is `unknown_card` with both NULL. A rerun skips everything that is not `pending`: an unknown card is never retried and never raises a second exception. Migration `00002_posting.sql` adds check constraints on `status` and `match_kind`, and grants `pour_app` update on `status`, `match_kind`, `ledger_tx_id` and `updated_at`.
9. **Events:** a posted record inserts `clearing.record.posted` (`match_kind` empty for a refund), plus a `clearing.exception` in the same transaction when it raised one. Record-level exceptions carry `seq` and `lifecycle_id` and no `detail`. Both go on `drizzle.clearing.v1`, keyed by business date.
10. **Errors:** a `ResolveCard` refusal with policy's `REASON_CARD_NOT_FOUND` is the unknown-card path: the record becomes `unknown_card`, `clearing.exception{unknown_card}` is published, the batch becomes `blocked` with the activity's run ID, and the run goes on. Every other error, including a deterministic ledger refusal, is returned and the activity retries; posted records are skipped on the retry. Errors name the file ID and `seq`, never the card hash.
11. **Fakes:** `FakePolicy` and `FakeLedger` in `pourtest`, as above. The tests assert what `pour` sends, stores and publishes; the ledger's own tests cover the match arithmetic.
12. **Wiring:** `pour` reads `DRIZZLE_LEDGER_TARGET` (default `localhost:9101`) and `DRIZZLE_POLICY_TARGET` (default `localhost:9111`), the names and defaults card-auth uses, and dials both with `otelgrpc`. There is no readiness wait, because the activity retries. In Compose, `pour` depends on a healthy `ledger` and `policy`.

## Consequences

- Each record reaches the ledger under one key and commits its events once, whatever the retries and overlaps.
- An unknown card blocks the day's batch but never fails the run. The step that computes the net must leave a blocked batch blocked. It must also derive "blocked" again from the records (any `unknown_card` record on the accepted file blocks the day), not trust the batch row alone: a new run after a failed one resets the batch to `running`, and posting skips `unknown_card` records, so nothing would block the batch again. Reopening an `unknown_card` record waits for `ResumeDay` in M5.
- A deterministic ledger refusal (a reused key with another body, an unknown account, an invalid posting) retries until an operator steps in. This is a marked shortcut, revisited with `ResumeDay` in M5.
- `pour` now depends on policy and the ledger at run time. Either one being down delays the close and loses nothing.
- `pour` has a third fake ledger in the repository. Moving the fakes to a shared package is a possible follow-up.
