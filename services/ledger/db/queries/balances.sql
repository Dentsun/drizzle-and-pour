-- name: GetBalanceByID :one
select a.id, a.code, a.currency, b.posted_minor, b.held_minor
  from accounts a join balances b on b.account_id = a.id
 where a.id = @id;

-- name: GetBalanceByCode :one
select a.id, a.code, a.currency, b.posted_minor, b.held_minor
  from accounts a join balances b on b.account_id = a.id
 where a.code = @code;

-- name: ApplyPostedDelta :execrows
-- One statement is both the funds check and the update, so two callers cannot both pass (INV-4 style).
-- min_available = 0 means no funds check; zero rows affected means the check failed.
update balances
   set posted_minor = posted_minor + @delta::bigint, version = version + 1
 where account_id = @account_id
   and (@min_available::bigint = 0 or posted_minor - held_minor >= @min_available::bigint);

-- name: LockBalances :many
-- Locks the rows in ascending account ID, the order applyBalances updates them in, so a caller that needs to read a
-- balance before posting can do so without breaking the lock order.
select account_id, posted_minor, held_minor from balances
 where account_id = any(@account_ids::uuid[])
 order by account_id
 for no key update;

-- name: SummarizeCustomer :one
-- The main account's stored balance and the totals over it and its sub-accounts, in one statement and so one snapshot.
-- Sub-account codes are exactly those in the byte range [<code>:agent:, <code>:agent;) (';' follows ':'), an index
-- condition on accounts_code_bytes_idx. The main account is added outside: an OR with it turns the range into a full
-- scan. A byte range, not LIKE: '_' and '%' may appear in a code. A total beyond bigint fails.
select m.id, m.code, m.currency, mb.posted_minor, mb.held_minor,
       (mb.posted_minor + s.posted_minor)::bigint as total_posted_minor,
       (mb.held_minor + s.held_minor)::bigint as total_held_minor,
       s.subaccount_count, s.other_currency_count
  from accounts m
  join balances mb on mb.account_id = m.id
 cross join lateral (
   select coalesce(sum(b.posted_minor), 0)::bigint as posted_minor,
          coalesce(sum(b.held_minor), 0)::bigint as held_minor,
          count(*)::int as subaccount_count,
          (count(*) filter (where a.currency <> m.currency))::int as other_currency_count
     from accounts a join balances b on b.account_id = a.id
    where (a.code collate "C") >= m.code || ':agent:' and (a.code collate "C") < m.code || ':agent;'
 ) s
 where m.code = @code;
