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
-- Newest first by ID (a UUIDv7, so by creation time). The caller asks for one more row than a page to know whether a
-- next page exists.
select * from subaccounts
 where account_id = @account_id and (sqlc.narg('after')::uuid is null or id < sqlc.narg('after')::uuid)
 order by id desc limit @max;
