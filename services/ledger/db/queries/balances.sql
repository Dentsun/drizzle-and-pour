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
