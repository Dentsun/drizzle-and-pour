-- name: InsertSubaccount :one
-- No row back means the reference is already used on this account.
insert into subaccounts (account_id, name, reference, per_txn_limit_minor, daily_limit_minor, blocked_mccs, allowed_merchants,
                    expires_at, create_fingerprint, opening_allocation_minor, created_by_client_id)
values (@account_id, @name, @reference, @per_txn_limit_minor, @daily_limit_minor, @blocked_mccs, @allowed_merchants,
        @expires_at, @create_fingerprint, @opening_allocation_minor, sqlc.narg('created_by_client_id'))
on conflict (account_id, reference) do nothing
returning id;

-- name: GetSubaccountByRef :one
select * from subaccounts where account_id = @account_id and reference = @reference;

-- name: LockSubaccount :one
select * from subaccounts where id = @id for update;

-- name: GetSubaccountForCustomer :one
-- The customer ID comes from the token: another customer's sub-account is no row, like an unknown one.
select sa.* from subaccounts sa join accounts a on a.id = sa.account_id
 where sa.id = @id and a.customer_id = @customer_id;

-- name: LockSubaccountForCustomer :one
select sa.* from subaccounts sa join accounts a on a.id = sa.account_id
 where sa.id = @id and a.customer_id = @customer_id
   for update of sa;

-- name: SetSubaccountLedgerAccount :exec
update subaccounts set ledger_account_id = @ledger_account_id, updated_at = now() where id = @id;

-- name: SetOpeningAllocationStatus :exec
update subaccounts set opening_allocation_status = @status, updated_at = now() where id = @id;

-- name: ActivateSubaccount :one
-- Only a pending sub-account activates, so a concurrent or repeated finish publishes subaccount.created once.
update subaccounts set status = 'active', updated_at = now() where id = @id and status = 'pending'
returning *;

-- name: UpdateSubaccount :one
-- The caller holds the row lock and has decided something changed: every change raises the version.
update subaccounts
   set status = @status, per_txn_limit_minor = @per_txn_limit_minor, daily_limit_minor = @daily_limit_minor,
       blocked_mccs = @blocked_mccs, allowed_merchants = @allowed_merchants, expires_at = @expires_at,
       version = version + 1, updated_at = now()
 where id = @id
returning *;

-- name: ListClosingSubaccountIDs :many
-- Keyset pages, so a pass can walk every closing sub-account however many are stuck.
select id from subaccounts where status = 'closing' and id > @after order by id limit @max;

-- name: LockClosingSubaccount :one
-- Skips a sub-account another replica is closing.
select * from subaccounts where id = @id and status = 'closing' for update skip locked;

-- name: FinishClosingSubaccount :one
update subaccounts set status = 'closed', version = version + 1, updated_at = now() where id = @id and status = 'closing'
returning *;

-- name: ListSubaccountsForAccount :many
-- One page, newest first by ID (a UUIDv7, so by creation time) unless @sort is 'recent' (latest card use) or 'active'
-- (transactions in the seven days). The caller asks for one more row than a page to know whether a next page exists. The
-- open card and the activity come in the same query; only last4 and status are read from the card, never the number's hash.
-- @since is the first of the seven UTC days the count covers. A day row's last_used_at lies on that day, so the newest
-- day's row holds the latest use.
-- The keyset is (k.t, k.n, id), descending: k.t is the latest use when sorting by recent and k.n the week's count when
-- sorting by active, each a constant otherwise, so one comparison serves every sort. A never-used sub-account has
-- -infinity as k.t, which sorts it last; a cursor that holds no time means -infinity. @status and @q are empty for no
-- filter; @q matches inside the name, ignoring case, with no wildcard characters.
select sqlc.embed(sa), c.last4 as card_last4, c.status as card_status, latest.last_used_at, act.transactions_7d
  from subaccounts sa
  left join cards c on c.subaccount_id = sa.id and c.status <> 'closed'
  left join subaccount_activity latest on latest.subaccount_id = sa.id and latest.day = (select max(a.day) from subaccount_activity a where a.subaccount_id = sa.id)
 cross join lateral (select coalesce(sum(a.transactions), 0)::bigint as transactions_7d from subaccount_activity a where a.subaccount_id = sa.id and a.day >= @since::date) act
 cross join lateral (select case when @sort::text = 'recent' then coalesce(latest.last_used_at, '-infinity'::timestamptz) else '-infinity'::timestamptz end as t,
                            case when @sort::text = 'active' then act.transactions_7d else 0::bigint end as n) k
 where sa.account_id = @account_id
   and (@status::text = '' or sa.status = @status::text)
   and (@q::text = '' or strpos(lower(sa.name), lower(@q::text)) > 0)
   and (@has_after::boolean = false or (k.t, k.n, sa.id) < (coalesce(sqlc.narg('after_t')::timestamptz, '-infinity'::timestamptz), @after_n::bigint, @after_id::uuid))
 order by k.t desc, k.n desc, sa.id desc limit @max;

-- name: CountSubaccountsForAccount :one
-- The account's sub-accounts by status, and how many of them @status and @q match (both empty: all).
select count(*)::bigint as total,
       (count(*) filter (where status = 'active'))::bigint as active,
       (count(*) filter (where status = 'frozen'))::bigint as frozen,
       (count(*) filter (where (@status::text = '' or status = @status::text) and (@q::text = '' or strpos(lower(name), lower(@q::text)) > 0)))::bigint as matched
  from subaccounts where account_id = @account_id;

-- name: GetSubaccountReadSide :one
-- The same card summary and activity as the list, for one sub-account the caller already checked is the customer's.
select c.last4 as card_last4, c.status as card_status, latest.last_used_at,
       (select coalesce(sum(a.transactions), 0)::bigint from subaccount_activity a where a.subaccount_id = sa.id and a.day >= @since::date) as transactions_7d
  from subaccounts sa
  left join cards c on c.subaccount_id = sa.id and c.status <> 'closed'
  left join subaccount_activity latest on latest.subaccount_id = sa.id and latest.day = (select max(a.day) from subaccount_activity a where a.subaccount_id = sa.id)
 where sa.id = @id;
