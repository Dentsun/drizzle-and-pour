# Ledger design (milestone M1)

Status: **agreed, simplified to an MVP on 2026-12-04**. Decisions are recorded in ADRs 0017 (design), 0018 (holds), 0019 (treasury posts deposits and sweeps) and 0020 (adjustments, point-in-time balances, paging); ADRs 0021 to 0023 cover capture keys, events and the invariant job. Cites only the public invariants (INV-1 to INV-9 in `AGENTS.md`), so it can be read without the private spec.

The ledger is the one place money state lives. This is a personal learning project, so the design is a strong MVP: it solves the real pain points with the least machinery, and section 9 lists what was deliberately left out and when to bring it back.

## 1. What the ledger must guarantee

| ID | Guarantee | Plain meaning |
| --- | --- | --- |
| INV-1 | Every transaction balances | One posting never creates or destroys money |
| INV-2 | Trial balance is zero | Across all accounts, debits equal credits |
| INV-3 | Entries are append-only | History is never edited |
| INV-4 | Authorization can't overspend | Reserving funds for a card tap never takes available below zero |
| INV-5 | Idempotent | The same key gives one effect |
| INV-6 | Holds end exactly once | Captured, reversed or expired, and captured money is posted once |

Target: 100 authorizations per second, and a crash at any point leaves no duplicate or half-applied operation.

## 2. The design in four ideas

1. **Entries are the truth; balances are a checked cache.** Entries are immutable facts. A balance row per account exists to lock and to run the funds check; a replay rebuilds balances from entries and compares.
2. **The database refuses the worst states.** A commit-time trigger rejects unbalanced transactions; missing privileges reject edits to history; a unique key rejects duplicates.
3. **Every check is part of the statement it protects.** "Enough money?" and "reserve it" are one `UPDATE ... WHERE`, so two taps cannot both pass.
4. **Every mutating call carries a key derived from its cause.** A repeat returns the stored result.

## 3. The format

An entry has a direction (`D` or `C`) and a **positive** amount in cents (`bigint`, no floats). A transaction is a set of entries whose debits equal its credits. A **hold is never a posting**: it reserves money without moving any, so it changes `held_minor`, not entries.

Each account kind has a normal side, the side that increases it: asset and expense are debit-normal; liability, revenue and equity are credit-normal. `balances.posted_minor` is stored in the normal direction, so a customer owed $78 shows +7800, and `available = posted_minor - held_minor`.

### Worked example (cents)

Interchange on $22.00 is 1.5% + $0.05 = 33 + 5 = 38.

| # | Event | Type | Entries | Balances afterwards (posted / held) |
| --- | --- | --- | --- | --- |
| 1 | Seed capital $1,000.00 | `capital` | D `treasury_usdc` 100000; C `equity_capital` 100000 | treasury 100000; equity 100000 |
| 2 | Alice deposits $100.00 USDC | `deposit_usdc` | D `deposit_usdc` 10000; C `customer:alice` 10000 | deposit_usdc 10000; alice 10000 / 0 |
| 3 | Deposit swept to treasury | `sweep` | D `treasury_usdc` 10000; C `deposit_usdc` 10000 | treasury 110000; deposit_usdc 0 |
| 4 | Card authorization $20.00 | none (a hold) | none | alice 10000 / **2000**, available 8000 |
| 5 | Clearing of $22.00 (a tip) | `clearing` | D `customer:alice` 2200; C `network_payable` 2162; C `interchange_revenue` 38 | alice **7800** / 0; network_payable 2162; revenue 38; hold `captured` |
| 6 | Day-end settlement in USDC | `settlement` | D `network_payable` 2162; C `treasury_usdc` 2162 | network_payable 0; treasury 107838 |

Trial balance after step 6: debit-normal `treasury_usdc` 107838 = credit-normal 100000 + 7800 + 38. It is zero after every step, including step 4, since a hold moves no posted balance. Also shown: step 5 posts $22.00 although $20.00 was held (tips are normal); holding $80.01 after step 4 is refused with `INSUFFICIENT_FUNDS` and writes no row; the same clearing key sent twice posts once.

## 4. Accounts and posting rules

System accounts are seeded by the migration with fixed IDs; `CreateAccount` accepts only a customer's main account `customer:<id>` and its agents' sub-accounts `customer:<id>:agent:<agent>`, each part non-empty with no `:` or whitespace (a typo can't create a phantom system account, and no id can pose as another customer's agent).

| Code | Kind | Normal |
| --- | --- | --- |
| `customer:<id>` | liability | credit |
| `customer:<id>:agent:<agent>` | liability | credit |
| `treasury_usdc`, `deposit_usdc`, `bank_cash`, `ramp_in_transit` | asset | debit |
| `network_payable`, `suspense` | liability | credit |
| `interchange_revenue` | revenue | credit |
| `equity_capital` | equity | credit |

The ledger holds a small Go table of which account kinds each transaction type may debit and credit, and refuses misfits (`INVALID_POSTING`); callers send explicit entries, except that `CaptureHold` builds purchase clearing itself.

| Type | Debit | Credit |
| --- | --- | --- |
| `capital` | `treasury_usdc` or `bank_cash` | `equity_capital` |
| `deposit_usdc` / `sweep` | `deposit_usdc` / `treasury_usdc` | `customer:*` / `deposit_usdc` |
| `deposit_ach` | `bank_cash` | `customer:*` |
| `ach_return` | `customer:*` | `bank_cash` |
| `clearing` | `customer:*` | `network_payable` (amount less interchange), `interchange_revenue` |
| `refund` | `network_payable`, `interchange_revenue` | `customer:*` |
| `ramp_out` / `ramp_in` | `ramp_in_transit` / `treasury_usdc` | `bank_cash` / `ramp_in_transit` |
| `suspense_in` | `treasury_usdc` | `suspense` |
| `settlement` | `network_payable` | `treasury_usdc` |
| `adjustment` | any account | any account |
| `agent_allocate` / `agent_return` | `customer:<id>` / `customer:<id>:agent:*` | `customer:<id>:agent:*` / `customer:<id>` (the same `<id>`, ADR 0027) |

**Overdrafts.** Only `clearing` and `ach_return` debit a customer without a funds check, so no other path can overdraw one. Those two record money already owed (tips, a late clearing, a returned deposit that was spent), so the ledger posts them and publishes `account.overdrawn` rather than refuse. A negative customer cannot open new holds (available is below zero), and a later deposit repays the debt. Authorization itself can never overdraw (INV-4).

**Corrections (ADR 0020).** INV-3 says a mistake is fixed by a new transaction. `adjustment` is the operator's tool for that: balanced entries over any accounts, with `reference.reason` and `reference.authorized_by` required and non-empty, and an optional `reverses` naming the transaction it corrects (nothing checks that it mirrors it). It may debit a customer only within that customer's available funds (the same conditional update as a hold), so it is not a third way to overdraw. Reducing how often it happens (tip buffer, hold lifetimes, an ACH funds delay) belongs to `policy` and `accounts-api`.

**Agent postings (ADR 0027).** `agent_allocate` and `agent_return` debit a customer-side account, so they are funds-checked the same way as an `adjustment`, and are refused unless every account belongs to one customer.

## 5. Holds

A hold reserves part of a customer's balance for one card transaction; `lifecycle_id` (the network's ID for the whole transaction) is unique. `balances.held_minor` is the sum of the account's active holds.

| Operation | Effect |
| --- | --- |
| `PlaceHold(A)` / `IncrementHold(I)` | held + amount, only if `posted - held >= amount` |
| `ReleaseHold` partial / full | held - released amount; full sets status `reversed` |
| `CaptureHold` | posts the clearing transaction, captured + amount, held shrinks (not below 0); a final capture sets `captured` and releases the rest |
| `ExpireHolds(as_of)` | active holds past `expires_at` become `expired`, held released |

States: one `active` state, three final states (`captured`, `reversed`, `expired`). Every transition says `WHERE status = 'active'`, so a final hold never changes.

**Voids and tombstones (ADR 0018).** A reversal can overtake the authorization it cancels, and a timed-out authorization is voided while its hold call may still be in flight. A whole-authorization void with no hold leaves a `reversed` hold row, so a late `PlaceHold` fails with `LIFECYCLE_REVERSED`. Voiding a timed-out **increment** releases only that increment's amount (never the base hold); if the increment hasn't landed, a `tombstone` row under the increment's own key makes a late `IncrementHold` fail. With no hold at all, the void leaves a `pending` hold row (zero amounts) to carry that tombstone: the late base `PlaceHold` takes the row over and lands, the late increment fails. `ReleaseHoldRequest` names no account, so a lifecycle tombstone borrows the seeded `suspense` account to satisfy `holds.account_id`; the row is never active, so it counts in no balance. An increment is voided once per hold (ADR 0037): the first void's `reverse` row carries `voids_key` and a unique index backs it, so a second void under another release key releases nothing.

## 6. How each guarantee is enforced and proven

| ID | Mechanism | Test (planned name) | Failure it prevents |
| --- | --- | --- | --- |
| INV-1 | Deferred constraint trigger on `transactions` and `entries`: at least 2 entries, debits = credits at commit. The service validates first for a clear `UNBALANCED` error | `TestDB_UnbalancedInsertRejectedAtCommit` (raw SQL, bypassing the service); `TestDB_ZeroEntryTransactionRejected`; `TestProperty_BooksBalance` | Money created or destroyed |
| INV-2 | Balances change in the same transaction as entries; `TrialBalance` and the minute job compare entries and balances in one snapshot | `TestProperty_BooksBalance`, `TestProperty_ReplayMatchesStored`; `TestInvariantJob_DetectsCorruptedBalance`; `TestTrialBalance_AsOfIgnoresLaterPostings` | Balance rows drifting from entries |
| INV-3 | The service role has only `SELECT, INSERT` on `transactions`, `entries`, `hold_events`, `accounts` | `TestAppendOnly_UpdateDeleteRefused` (connects as the service role, never the owner) | Rewriting history |
| INV-4 | `PlaceHold` and `IncrementHold` are one `UPDATE balances ... WHERE posted - held >= $amount`; zero rows rolls back everything, including the new hold row | `TestPlaceHold_InsufficientFunds`; `TestPlaceHold_ConcurrentCannotOverspend`; `TestProperty_NoOverspend` | Two taps spending one dollar |
| INV-5 | Unique `idempotency_key` on `transactions` and `hold_events`; the insert comes first, a conflict reads the stored result (`CaptureHold` is the exception: it locks the hold, then the balance rows in ascending ID, then inserts, because its `overdrawn` flag must be stored in the insert-only transaction row) | duplicate-request and concurrent-request test per mutating RPC; `TestProperty_IdempotentReplay` | A retry posting twice |
| INV-6 | Status `CHECK`; every transition is `WHERE status = 'active'`; a capture and its clearing transaction commit together under one unique key | `TestHold_FinalStateIsFinal`; `TestCaptureHold_PostsExactlyOnce`; `TestProperty_HoldStateMachine` | A hold captured twice or revived |

The **replay check** (`internal/replay`) rebuilds `posted_minor` from `entries` (signed by normal side), checks every committed transaction balances and the stored trial balance is zero, and compares each account's `held_minor` with its active holds and each hold with its `hold_events`; it flags any difference with the stored rows. It runs as the property `TestProperty_ReplayMatchesStored` and as a job every minute that exports `ledger_invariant_ok` (ADR 0023).

## 7. Concurrency

- Writes run at **`READ COMMITTED`**; races are closed inside the statements (conditional updates, unique keys).
- **One lock order: holds before balances, ascending ID inside each.** Every operation follows it, so a deadlock cycle cannot form. `ExpireHolds` handles one hold per transaction to keep it.
- **Duplicates serialize on the unique index:** the second request waits for the first, then reads its result. If the first rolls back, the second proceeds on its own. For `CaptureHold` they queue on the hold row, or on the first balance row for a force post, and then meet the index (ADR 0021).
- `TrialBalance` and the replay use `REPEATABLE READ, READ ONLY` for a consistent snapshot.
- `network_payable` and `interchange_revenue` are written by every clearing, so those rows serialize clearing. Fine for a sequential day close, and holds touch only the customer row.
- `created_at` is database time for audit only; business dates and expiry cut-offs come from callers.

**Reads (ADR 0020).** `GetBalance` and `TrialBalance` take an optional `as_of` timestamp. With it, balances are rebuilt from the entries of transactions created at or before that instant (posted only: holds keep no history, so `held_minor` is 0 and available equals posted). Reconciliation uses it to compare the ledger with the chain and the bank at one moment. `ListTransactions` and `ListHolds` page by keyset: ascending by ID (time-ordered under `uuidv7()`), `limit` (default 50, maximum 200) and a `page_token` that is the last ID seen. ADR 0023 adds the details: `as_of` is the transaction's `created_at` and a time later than the database clock is refused; without `as_of`, `TrialBalance` reads the stored balances; the reads run in `REPEATABLE READ, READ ONLY`; and a row that commits behind the cursor is not revisited.

## 8. The schema

The migration is the source of truth once it exists. The service connects as `ledger_app`, never as the table owner. IDs use `uuidv7()` (PostgreSQL 18+).

```sql
create table accounts (
  id uuid primary key default uuidv7(), code text not null unique,
  kind text not null check (kind in ('asset','liability','revenue','expense','equity')),
  currency char(3) not null default 'USD', created_at timestamptz not null default now()
);
create table balances (
  account_id   uuid primary key references accounts(id),
  posted_minor bigint not null default 0,            -- in the account's normal direction
  held_minor   bigint not null default 0 check (held_minor >= 0),
  version      bigint not null default 0
);
create table transactions (
  id uuid primary key default uuidv7(), idempotency_key text not null unique,
  type text not null, business_date date not null,    -- business_date comes from the caller
  reference jsonb not null,                           -- the cause: lifecycle_id, clearing_record_id, tx_hash ...; keys starting ledger_ are the ledger's own (ADR 0021)
  reverses uuid unique references transactions(id),   -- reserved; reversal logic is deferred
  created_at timestamptz not null default now()
);
create table entries (
  id uuid primary key default uuidv7(),
  transaction_id uuid not null references transactions(id),
  account_id uuid not null references accounts(id),
  direction char(1) not null check (direction in ('D','C')),
  amount_minor bigint not null check (amount_minor > 0)
);
create table holds (
  id uuid primary key default uuidv7(), account_id uuid not null references accounts(id),
  lifecycle_id text not null unique,
  authorized_minor bigint not null, captured_minor bigint not null default 0,
  held_minor bigint not null check (held_minor >= 0),
  status text not null check (status in ('pending','active','captured','reversed','expired')),
  expires_at timestamptz not null,
  created_at timestamptz not null default now(), updated_at timestamptz not null default now()
);
create table hold_events (
  id uuid primary key default uuidv7(), hold_id uuid not null references holds(id),
  idempotency_key text not null unique,
  kind text not null check (kind in ('place','increment','reverse','capture','expire','tombstone')),
  amount_minor bigint not null, created_at timestamptz not null default now(),
  voids_key text check (voids_key is null or kind = 'reverse')  -- ADR 0037
);
create unique index hold_events_one_void_per_increment on hold_events (hold_id, voids_key) where voids_key is not null;
create table outbox (
  id uuid primary key default uuidv7(), aggregate_type text not null, aggregate_id text not null,
  event_type text not null, payload bytea not null, traceparent text,
  created_at timestamptz not null default now()
);
-- plus indexes: entries (account_id, id), entries (account_id, transaction_id), entries (transaction_id),
-- transactions (business_date), transactions (created_at), holds (expires_at) where status = 'active',
-- holds (account_id, id)  -- the two account indexes serve the account-filtered lists, ADR 0041
```

The one trigger and the grants, in outline:

```sql
-- INV-1: fires at commit, on both tables, so a transaction with no entries is caught too
create function assert_balanced(t uuid) returns void language plpgsql as $$
declare r record;
begin
  select count(*) n,
         coalesce(sum(amount_minor) filter (where direction = 'D'), 0) d,
         coalesce(sum(amount_minor) filter (where direction = 'C'), 0) c
    into r from entries where transaction_id = t;
  if r.n < 2 or r.d <> r.c then
    raise exception 'transaction % is unbalanced', t using errcode = 'check_violation';
  end if;
end $$;
-- constraint triggers: deferrable initially deferred, after insert, on entries (t = transaction_id) and transactions (t = id)

revoke all on all tables in schema public from ledger_app;
grant select, insert on accounts, transactions, entries, hold_events to ledger_app;   -- INV-3
grant select, insert, update on balances, holds to ledger_app;
grant select, insert, delete on outbox to ledger_app;                                  -- delete: the daily prune
```

The ledger has no `inbox` table: it consumes no events (ADR 0019).

### Events

The ledger only publishes. Each call collects its events while it changes state and `inTx` inserts them with `outbox.Insert` on the same transaction, after the change and before the commit; a call that creates nothing (a replay, a no-op, a refusal) collects none. Five events, protobuf payloads inside the shared `Envelope` (ADR 0022):

- `hold.placed`, `hold.changed`, `hold.released` on topic `drizzle.hold.v1`, keyed by the customer account. `hold.released` carries the reason (`REVERSED`, `EXPIRED`, `CAPTURED`) so the `policy` consumer lowers its daily-limit counter only for the first two.
- `transaction.posted` and `account.overdrawn` on topic `drizzle.ledger.v1`. `account.overdrawn` follows the rule `CaptureHold` already uses for its `overdrawn` answer: the customer's `posted - held` is below zero once the posting, and for a capture the hold release, are applied.

The held balance of every hold can be rebuilt from its events (placed plus incremented less released), which the integration tests use as a check on duplicates and gaps. The per-event table is in `services/ledger/README.md`.

## 9. Left out on purpose

Each item is a sound upgrade. Bring it back when the trigger in the right column happens.

| Left out | Bring back when |
| --- | --- |
| Request fingerprint on idempotency keys (same key, different payload returns an error instead of the old result) | A caller bug of that kind shows up, or before external callers exist |
| `entry_count` seal and single-currency check on the balance trigger (stops a later balanced pair being added to an old transaction) | Before multi-currency, or before anyone can run SQL against the database |
| Reject triggers on top of privileges (stops the table owner editing history), and a trigger forbidding updates to a finished hold | Before the database is shared or hosted |
| Hash chain over entries | A tamper-evidence requirement |
| `CHECK` that asset balances stay non-negative; `CHECK` tying hold amounts to status | After the replay check has caught a real bug of that kind |
| `held_delta` and capture link on `hold_events` (rebuild holds from events alone) | When event-sourced audit of holds is wanted |
| Mirror check on corrections (an `adjustment` may name `reverses`, but nothing verifies it mirrors the original) | Corrections become frequent or are made by more than a few operators |
| Receivable account for overdrafts | Customer debts must be tracked and collected |
| Sharded or per-day hot accounts, partitioning, snapshots | Throughput or volume grows well beyond the demo |
| Multi-currency and FX | Never in v1 (USD cents; a USDC amount that isn't a whole number of cents needs a rounding rule in `treasury`) |

## 10. Proof recipes (once M1 lands)

In `psql` as `ledger_app`:

1. **Unbalanced is refused.** Insert a transaction with one `D` entry of 100 and one `C` entry of 99 and `COMMIT`. Expect `ERROR: transaction ... is unbalanced`.
2. **History can't be edited.** `UPDATE entries SET amount_minor = 1;` and `DELETE FROM entries;` fail with permission denied.
3. **No overspend.** With an account at posted 8000 and nothing held, send `PlaceHold` for 8001 over gRPC: `INSUFFICIENT_FUNDS`, and `select * from holds` shows no row.
4. **Repeat is one effect.** Send the same `PostTransaction` twice; `select count(*) from transactions where idempotency_key = '...'` returns 1.
