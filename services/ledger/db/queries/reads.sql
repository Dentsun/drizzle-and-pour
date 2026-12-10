-- name: IsFuture :one
-- The database clock decides what "future" means: the ledger has no clock of its own.
select @at::timestamptz > now() as future;

-- name: ListAccountsWithBalances :many
-- has_balance is false for an account whose balance row is missing, which only a broken ledger has.
select a.id, a.code, a.kind, a.currency,
       coalesce(b.posted_minor, 0)::bigint as posted_minor, coalesce(b.held_minor, 0)::bigint as held_minor,
       (b.account_id is not null)::boolean as has_balance
  from accounts a left join balances b on b.account_id = a.id
 order by a.code;

-- name: ListAccounts :many
select id, code, kind, currency, created_at from accounts order by code;

-- name: SumEntriesByAccount :many
-- Debit and credit totals per account over the entries of transactions created at or before as_of (all of them when
-- as_of is null), for one account when account_id is set. created_at is the ledger's only point in time (ADR 0020).
select e.account_id, e.direction, sum(e.amount_minor)::bigint as total_minor
  from entries e join transactions t on t.id = e.transaction_id
 where (sqlc.narg('as_of')::timestamptz is null or t.created_at <= sqlc.narg('as_of'))
   and (sqlc.narg('account_id')::uuid is null or e.account_id = sqlc.narg('account_id'))
 group by e.account_id, e.direction;

-- name: ListEntriesByTransactions :many
select e.transaction_id, a.code, e.direction, e.amount_minor
  from entries e join accounts a on a.id = e.account_id
 where e.transaction_id = any(@transaction_ids::uuid[])
 order by e.transaction_id, e.id;

-- name: ListTransactionsAfter :many
select t.id, t.idempotency_key, t.type, t.business_date, t.reference, t.reverses, t.created_at
  from transactions t
 where t.id > @after
   and (sqlc.narg('from_date')::date is null or t.business_date >= sqlc.narg('from_date'))
   and (sqlc.narg('to_date')::date is null or t.business_date <= sqlc.narg('to_date'))
 order by t.id limit @page_size::int;

-- name: ListTransactionsBefore :many
select t.id, t.idempotency_key, t.type, t.business_date, t.reference, t.reverses, t.created_at
  from transactions t
 where t.id < @before
   and (sqlc.narg('from_date')::date is null or t.business_date >= sqlc.narg('from_date'))
   and (sqlc.narg('to_date')::date is null or t.business_date <= sqlc.narg('to_date'))
 order by t.id desc limit @page_size::int;

-- name: ListAccountTransactionsAfter :many
-- The page of IDs comes from entries_account_id_transaction_id_idx with account_id as a plain equality, then the
-- transactions are fetched by primary key, so the cost is the page's own rows whatever else the ledger holds (ADR 0041).
-- A join here lets the planner seq-scan transactions under a generic plan. distinct: one transaction may have
-- several entries on the account.
-- The business-date range is checked inside the page of IDs, so a page is full whenever the account has more in range.
-- shortcut: a range with few rows on an account with a long history walks that account's entries (one primary-key probe
-- each); add a (business_date, id) index and drive from it when an account's history makes that slow.
select t.id, t.idempotency_key, t.type, t.business_date, t.reference, t.reverses, t.created_at
  from transactions t
 where t.id = any(array(select distinct e.transaction_id from entries e
                         where e.account_id = @account_id and e.transaction_id > @after
                           and (sqlc.narg('from_date')::date is null and sqlc.narg('to_date')::date is null
                                or exists (select 1 from transactions x where x.id = e.transaction_id
                                              and (sqlc.narg('from_date')::date is null or x.business_date >= sqlc.narg('from_date'))
                                              and (sqlc.narg('to_date')::date is null or x.business_date <= sqlc.narg('to_date'))))
                         order by e.transaction_id limit @page_size::int))
 order by t.id;

-- name: ListAccountTransactionsBefore :many
select t.id, t.idempotency_key, t.type, t.business_date, t.reference, t.reverses, t.created_at
  from transactions t
 where t.id = any(array(select distinct e.transaction_id from entries e
                         where e.account_id = @account_id and e.transaction_id < @before
                           and (sqlc.narg('from_date')::date is null and sqlc.narg('to_date')::date is null
                                or exists (select 1 from transactions x where x.id = e.transaction_id
                                              and (sqlc.narg('from_date')::date is null or x.business_date >= sqlc.narg('from_date'))
                                              and (sqlc.narg('to_date')::date is null or x.business_date <= sqlc.narg('to_date'))))
                         order by e.transaction_id desc limit @page_size::int))
 order by t.id desc;

-- name: ListHoldsAfter :many
-- The hold listings leave out pending rows: no hold has landed for them yet.
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds
 where id > @after
   and (sqlc.narg('status')::text is null and status <> 'pending' or status = sqlc.narg('status'))
 order by id limit @page_size::int;

-- name: ListHoldsBefore :many
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds
 where id < @before
   and (sqlc.narg('status')::text is null and status <> 'pending' or status = sqlc.narg('status'))
 order by id desc limit @page_size::int;

-- name: ListAccountHoldsAfter :many
-- account_id is a plain equality so holds_account_id_id_idx serves it even from a cached generic plan (ADR 0041).
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds
 where account_id = @account_id and id > @after
   and (sqlc.narg('status')::text is null and status <> 'pending' or status = sqlc.narg('status'))
 order by id limit @page_size::int;

-- name: ListAccountHoldsBefore :many
-- shortcut: the status filter runs after the account_id scan, so cost grows with the account's hold history; add a partial index on (account_id, id) where status = 'active' when that matters (ADR 0041).
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds
 where account_id = @account_id and id < @before
   and (sqlc.narg('status')::text is null and status <> 'pending' or status = sqlc.narg('status'))
 order by id desc limit @page_size::int;
