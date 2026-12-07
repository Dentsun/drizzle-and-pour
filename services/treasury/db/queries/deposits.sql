-- name: InsertDepositAddress :exec
-- A concurrent first call for the same account inserts nothing; the caller reads the stored row.
insert into deposit_addresses (account_id, ledger_account_code, address, key_label, created_at)
values (@account_id, @ledger_account_code, @address, @key_label, @now)
on conflict do nothing;

-- name: GetDepositAddress :one
select * from deposit_addresses where account_id = @account_id;

-- name: GetDepositAddressByAddress :one
select * from deposit_addresses where address = @address;

-- name: ListDepositAddresses :many
select * from deposit_addresses order by account_id;

-- name: InsertDeposit :execrows
-- Zero rows means the log is stored already.
insert into deposits (tx_hash, log_index, address, sender, kind, amount_base, credited_minor, dust_base, block_number,
                      block_hash, status, created_at, updated_at)
values (@tx_hash, @log_index, @address, @sender, @kind, @amount_base, @credited_minor, @dust_base, @block_number,
        @block_hash, 'detected', @now, @now)
on conflict (tx_hash, log_index) do nothing;

-- name: RedetectDeposit :exec
-- A transaction mined again after a reorg keeps its (tx_hash, log_index) in a new block. Only a row not yet confirmed
-- follows it; a confirmed or later row is final.
update deposits set block_number = @block_number, block_hash = @block_hash, status = 'detected', updated_at = @now
where tx_hash = @tx_hash and log_index = @log_index and status in ('detected', 'orphaned')
  and (status = 'orphaned' or block_hash <> @block_hash);

-- name: ListDetected :many
select * from deposits where status = 'detected' order by block_number, tx_hash, log_index;

-- name: OrphanDeposit :exec
update deposits set status = 'orphaned', updated_at = @now
where tx_hash = @tx_hash and log_index = @log_index and status = 'detected' and block_hash = @block_hash;

-- name: ConfirmDeposit :one
-- No row means a retry or a re-detect got there first: write no event.
update deposits set status = @status, block_time = @block_time, updated_at = @now
where tx_hash = @tx_hash and log_index = @log_index and status = 'detected' and block_hash = @block_hash
returning *;

-- name: ListToPost :many
select * from deposits where status = 'confirmed' and kind in ('deposit', 'capital', 'suspense_in')
order by block_number, tx_hash, log_index;

-- name: MarkCredited :exec
update deposits set status = 'credited', updated_at = @now
where tx_hash = @tx_hash and log_index = @log_index and status = 'confirmed';

-- name: ListToSweep :many
-- A sweep whose transfer failed, was cancelled or ended unverified ended for good and waits for the operator: starting
-- it again after Temporal forgot the closed run would send that intent a second time (an unverified one may still mine
-- on its nonce).
select d.* from deposits d where d.status = 'credited' and d.kind = 'deposit'
  and not exists (
    select 1 from transfers t
    where t.intent_key = 'sweep:' || d.tx_hash || ':' || d.log_index and t.status in ('failed', 'cancelled', 'unverified')
  )
order by d.block_number, d.tx_hash, d.log_index;

-- name: GetDeposit :one
select * from deposits where tx_hash = @tx_hash and log_index = @log_index;

-- name: MarkSwept :one
-- No row means a retry after the commit: sweep.confirmed is written once.
update deposits set status = 'swept', updated_at = @now
where tx_hash = @tx_hash and log_index = @log_index and status = 'credited'
returning *;

-- name: GetCursor :one
select * from chain_cursor where chain_id = @chain_id;

-- name: SeedCursor :exec
insert into chain_cursor (chain_id, last_block, last_hash, updated_at) values (@chain_id, @last_block, @last_hash, @now)
on conflict (chain_id) do nothing;

-- name: SetCursor :exec
update chain_cursor set last_block = @last_block, last_hash = @last_hash, updated_at = @now where chain_id = @chain_id;

-- name: SumDust :one
-- The sub-cent part of every credited deposit plus the whole of every deposit under one cent, at or below a block. The
-- sweep leg moves funds that are already counted, so it is left out.
select (coalesce(sum(dust_base) filter (where status in ('credited', 'swept')), 0) +
        coalesce(sum(amount_base) filter (where status = 'dust'), 0))::bigint as dust_base
from deposits where block_number <= sqlc.arg(block)::bigint and kind <> 'sweep';

-- name: ListPendingDeposits :many
-- Inflows on chain at or below a block that the ledger has not been told about yet. A ramp transfer is never posted by
-- the scanner: it stays pending until its order is confirmed, which is when the Ramp workflow has posted ramp_in.
select tx_hash, log_index, amount_base from deposits
where block_number <= sqlc.arg(block)::bigint and status in ('detected', 'confirmed') and kind <> 'sweep'
  and not (kind = 'ramp' and exists (
    select 1 from ramp_orders o where o.provider_tx_hash = deposits.tx_hash and o.status = 'confirmed'
  ))
order by block_number, tx_hash, log_index;

-- name: ListPendingTransfers :many
-- Outflows mined at or below a block and not yet confirmed.
select intent_key, kind, amount_base from transfers
where kind in ('settlement', 'sweep') and status = 'submitted' and block_number <= sqlc.arg(block)::bigint
order by intent_key;
