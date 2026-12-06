---
status: accepted
---

# Ledger lists filter by account, newest first

Decided for M2 task 2.3. `accounts-api` shows a customer's own activity, and the ledger's `ListTransactions` and `ListHolds` page every row of every account by ascending ID. Filtering in `accounts-api` would mean reading the whole ledger, and it must not read the ledger database (a service reads only its own).

Both requests gain optional fields, which is an additive proto change (`buf breaking` stays clean):

- `account_id`: only transactions with an entry on that account, or only holds on it. Each has its own account-filtered query with `account_id` as a plain equality, so a generic cached plan can use an index (see Consequences).
- `newest_first`: descending ID. The `page_token` is still the last ID served, so the next page continues downwards. An empty token starts at the top.
- `status` (`ListHolds` only): one hold status.

`accounts-api` then serves `GET /v1/accounts/{id}/transactions` as two parts: the account's active holds (a short list, requested with `status` active) and its posted transactions, newest first, with one cursor. Holds and transactions are not merged into one stream with a compound cursor.

## Considered Options

- **One merged stream of holds and transactions, ordered by ID, with one cursor:** a single list, but `accounts-api` fetches a page of each, merges and trims them, and a cursor can no longer say which table it points into. Rejected as more code for no gain the demo needs.
- **Filter in `accounts-api`:** reads every ledger row for every request. Rejected.
- **A new RPC per use:** two more RPCs that duplicate the paging code. Rejected for optional fields.

## Consequences

Existing callers send none of the new fields and see the old behaviour. Captured, reversed and expired holds are not listed on the account's activity: a captured hold shows up as its posted transaction, so a purchase moves from the holds list to the transactions list. Two indexes make the account-filtered lists cost their own page: `entries (account_id, transaction_id)` drives the transaction IDs (the page of IDs comes from the index and the transactions are then fetched by primary key; a join or an `exists` on `transactions` made the planner walk or scan the whole table, measured at about 300,000 rows read for a page of 5), and `holds (account_id, id)` serves the holds. The old `entries (account_id, id)` index stays; it is ordered by entry ID, so it cannot page by transaction ID. The unfiltered lists have their own plain queries with no account predicate. The account page reads the transactions first and the active holds second, each in its own snapshot, so the view is not atomic: a hold captured between the two reads drops out of both lists for one refresh (the other order would list it twice). Every ledger call from accounts-api has a 3-second deadline. Holds on one account stay a short list (they last until clearing or expiry), so the holds part is not paged.
