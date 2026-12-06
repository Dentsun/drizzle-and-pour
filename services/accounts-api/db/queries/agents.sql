-- name: InsertAgent :one
-- No row back means the external reference is already used on this account.
insert into agents (account_id, name, external_ref, per_txn_limit_minor, daily_limit_minor, blocked_mccs, allowed_merchants,
                    expires_at, create_fingerprint, opening_allocation_minor, created_by_client_id)
values (@account_id, @name, @external_ref, @per_txn_limit_minor, @daily_limit_minor, @blocked_mccs, @allowed_merchants,
        @expires_at, @create_fingerprint, @opening_allocation_minor, sqlc.narg('created_by_client_id'))
on conflict (account_id, external_ref) do nothing
returning id;

-- name: GetAgentByRef :one
select * from agents where account_id = @account_id and external_ref = @external_ref;

-- name: LockAgent :one
select * from agents where id = @id for update;

-- name: GetAgentForCustomer :one
-- The customer ID comes from the token: another customer's agent is no row, like an unknown one.
select ag.* from agents ag join accounts a on a.id = ag.account_id
 where ag.id = @id and a.customer_id = @customer_id;

-- name: LockAgentForCustomer :one
select ag.* from agents ag join accounts a on a.id = ag.account_id
 where ag.id = @id and a.customer_id = @customer_id
   for update of ag;

-- name: SetAgentLedgerAccount :exec
update agents set ledger_account_id = @ledger_account_id, updated_at = now() where id = @id;

-- name: SetOpeningAllocationStatus :exec
update agents set opening_allocation_status = @status, updated_at = now() where id = @id;

-- name: ActivateAgent :one
-- Only a pending agent activates, so a concurrent or repeated finish publishes agent.created once.
update agents set status = 'active', updated_at = now() where id = @id and status = 'pending'
returning *;

-- name: UpdateAgent :one
-- The caller holds the row lock and has decided something changed: every change raises the version.
update agents
   set status = @status, per_txn_limit_minor = @per_txn_limit_minor, daily_limit_minor = @daily_limit_minor,
       blocked_mccs = @blocked_mccs, allowed_merchants = @allowed_merchants, expires_at = @expires_at,
       version = version + 1, updated_at = now()
 where id = @id
returning *;

-- name: ListClosingAgentIDs :many
-- Keyset pages, so a pass can walk every closing agent however many are stuck.
select id from agents where status = 'closing' and id > @after order by id limit @max;

-- name: LockClosingAgent :one
-- Skips an agent another replica is closing.
select * from agents where id = @id and status = 'closing' for update skip locked;

-- name: FinishClosingAgent :one
update agents set status = 'closed', version = version + 1, updated_at = now() where id = @id and status = 'closing'
returning *;

-- name: ListAgentsForAccount :many
-- Newest first by ID (a UUIDv7, so by creation time). The caller asks for one more row than a page to know whether a
-- next page exists.
select * from agents
 where account_id = @account_id and (sqlc.narg('after')::uuid is null or id < sqlc.narg('after')::uuid)
 order by id desc limit @max;
