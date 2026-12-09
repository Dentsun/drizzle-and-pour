-- name: InsertFile :one
-- No row back means this date already has a file with the same hash.
insert into clearing_files (business_date, sha256, body_sha256, bytes, status, created_at, updated_at)
values (@business_date, @sha256, sqlc.narg('body_sha256'), sqlc.narg('bytes'), 'received', @now, @now)
on conflict (business_date, sha256) do nothing
returning id;

-- name: GetFileIDByHash :one
select id from clearing_files where business_date = @business_date and sha256 = @sha256;

-- name: LockFile :one
select * from clearing_files where id = @id and business_date = @business_date for update;

-- name: SetFileStatus :exec
update clearing_files set status = @status, updated_at = @now where id = @id;

-- name: MarkFileProcessed :execrows
-- Validated to processed happens once and no run resets it, so one row back means this call is the file's first
-- processing: the only one that publishes clearing.file.processed.
update clearing_files set status = 'processed', updated_at = @now where id = @id and status = 'validated';

-- name: InsertRecords :copyfrom
insert into clearing_records (file_id, seq, lifecycle_id, kind, pan_hmac, amount_minor, currency, interchange_minor, final,
                              mcc, merchant, approval_code, status, created_at, updated_at)
values (@file_id, @seq, @lifecycle_id, @kind, @pan_hmac, @amount_minor, @currency, @interchange_minor, @final,
        @mcc, @merchant, @approval_code, @status, @created_at, @updated_at);

-- name: StartBatch :exec
-- A close writes the batch for the run Temporal returned. Only a new run (after a failed one) changes the row: the
-- same run ID back means the run is still going or done, and its own outcome stays.
insert into settlement_batches (business_date, status, run_id, created_at, updated_at)
values (@business_date, 'running', @run_id, @now, @now)
on conflict (business_date) do update
set status = 'running', file_id = null, record_count = 0, block_reason = null, advice_net_minor = 0, run_id = excluded.run_id,
    updated_at = excluded.updated_at
where settlement_batches.run_id is distinct from excluded.run_id;

-- name: BlockBatch :execrows
-- One row back means the batch has just become blocked for this reason: only that call publishes settlement.blocked.
insert into settlement_batches (business_date, status, block_reason, run_id, created_at, updated_at)
values (@business_date, 'blocked', @block_reason, @run_id, @now, @now)
on conflict (business_date) do update
set status = 'blocked', block_reason = excluded.block_reason, run_id = excluded.run_id, updated_at = excluded.updated_at
where settlement_batches.status <> 'blocked' or settlement_batches.block_reason is distinct from excluded.block_reason;

-- name: AcceptFileIntoBatch :exec
insert into settlement_batches (business_date, status, file_id, record_count, run_id, created_at, updated_at)
values (@business_date, 'running', @file_id, @record_count, @run_id, @now, @now)
on conflict (business_date) do update
set status = 'running', file_id = excluded.file_id, record_count = excluded.record_count, block_reason = null,
    run_id = excluded.run_id, updated_at = excluded.updated_at;

-- name: GetBatch :one
select * from settlement_batches where business_date = @business_date;

-- name: ListBatches :many
select * from settlement_batches where business_date between @from_date and @to_date order by business_date desc;

-- name: ListPendingRecords :many
select * from clearing_records where file_id = @file_id and status = 'pending' order by seq;

-- name: MarkRecordPosted :execrows
-- No row means another attempt already handled the record.
update clearing_records set status = 'posted', match_kind = sqlc.narg('match_kind'), ledger_tx_id = @ledger_tx_id, updated_at = @now
where id = @id and status = 'pending';

-- name: MarkRecordUnknownCard :execrows
update clearing_records set status = 'unknown_card', updated_at = @now
where id = @id and status = 'pending';

-- name: ListAcceptedRecords :many
-- The date and the lifecycle each narrow the records when given; the service requires at least one of them.
select r.*, f.business_date from clearing_records r
join clearing_files f on f.id = r.file_id
where f.status in ('validated', 'processed')
  and (sqlc.narg('business_date')::date is null or f.business_date = sqlc.narg('business_date'))
  and (sqlc.narg('lifecycle_id')::text is null or r.lifecycle_id = sqlc.narg('lifecycle_id'))
order by f.business_date, r.seq;

-- name: SumRecords :one
-- The day's money from the records that reached the ledger, and how many records are not settled yet. The interchange
-- is the purchases' interchange less the refunds' take-backs (ADR 0099), so it may be negative.
select
  count(*)::int                                                                     as record_count,
  count(*) filter (where status = 'pending')::int                                   as pending,
  count(*) filter (where status = 'unknown_card')::int                              as unknown_cards,
  coalesce(sum(amount_minor) filter (where status = 'posted' and kind = 'purchase'), 0)::bigint as purchases_minor,
  coalesce(sum(amount_minor) filter (where status = 'posted' and kind = 'refund'), 0)::bigint   as refunds_minor,
  coalesce(sum(case when kind = 'refund' then -interchange_minor else interchange_minor end) filter (where status = 'posted'), 0)::bigint as interchange_minor
from clearing_records where file_id = @file_id;

-- name: ComputeBatch :execrows
-- No row means the batch is already computed or past it. Only a running batch, or one blocked by an unknown card, is
-- computed, so a late attempt never moves a later state, or another block, back to computed. Writing the file and the
-- count again makes a new run's reset batch whole, as the file was accepted by an earlier run. It says nothing about
-- whether the event went out: MarkFileProcessed does.
insert into settlement_batches (business_date, status, file_id, record_count, run_id, purchases_minor, refunds_minor, interchange_minor, net_minor, created_at, updated_at)
values (@business_date, 'computed', @file_id, @record_count, @run_id, @purchases_minor, @refunds_minor, @interchange_minor,
        @net_minor, @now, @now)
on conflict (business_date) do update
set status = 'computed', file_id = excluded.file_id, record_count = excluded.record_count, block_reason = null,
    run_id = excluded.run_id, purchases_minor = excluded.purchases_minor, refunds_minor = excluded.refunds_minor,
    interchange_minor = excluded.interchange_minor, net_minor = excluded.net_minor, updated_at = excluded.updated_at
where settlement_batches.status = 'running'
   or (settlement_batches.status = 'blocked' and settlement_batches.block_reason = 'unknown_card');

-- name: ReopenUnknownCards :execrows
-- After a resume the unknown cards are tried again; the batch stays blocked until ComputeNet computes it.
update clearing_records set status = 'pending', updated_at = @now where file_id = @file_id and status = 'unknown_card';

-- name: SetAdvice :one
-- Stores the network's advised net and says whether it matches the computed one. A batch blocked by a mismatch goes
-- back to computed once the advice matches; any other state is kept.
update settlement_batches
set advice_net_minor = @advice_net_minor,
    status = case when status = 'blocked' and block_reason = 'advice_mismatch' and net_minor = @advice_net_minor
                  then 'computed' else status end,
    block_reason = case when status = 'blocked' and block_reason = 'advice_mismatch' and net_minor = @advice_net_minor
                        then null else block_reason end,
    updated_at = @now
where business_date = @business_date
returning net_minor;

-- name: MarkSettling :execrows
-- The settlement transfer is requested. A batch blocked by a liquidity shortfall leaves the block here, once treasury
-- holds enough.
update settlement_batches
set status = 'settling', transfer_intent_key = @transfer_intent_key, tx_hash = coalesce(sqlc.narg('tx_hash'), tx_hash),
    block_reason = null, updated_at = @now
where business_date = @business_date and status in ('computed', 'blocked');

-- name: SetTxHash :exec
update settlement_batches set tx_hash = @tx_hash, updated_at = @now
where business_date = @business_date and tx_hash is distinct from @tx_hash;

-- name: MarkSettled :execrows
-- One row back means this call settled the day: the only one that publishes settlement.confirmed.
update settlement_batches set status = 'settled', tx_hash = @tx_hash, block_reason = null, updated_at = @now
where business_date = @business_date and status in ('settling', 'blocked');

-- name: MarkSettledNoTransfer :execrows
update settlement_batches set status = 'settled', updated_at = @now
where business_date = @business_date and status = 'computed';

-- name: MarkReceivable :execrows
update settlement_batches set status = 'receivable', updated_at = @now
where business_date = @business_date and status = 'computed';

-- name: LockBatch :one
select * from settlement_batches where business_date = @business_date for update;

-- name: RetryBatch :execrows
-- An operator's retry moves the day to its next settlement intent, only after the current one failed or was cancelled.
-- tx_hash belonged to that intent (treasury keeps it under the old key), so it is cleared: the batch never shows a
-- reverted hash next to the new key.
update settlement_batches
set status = 'settling', transfer_intent_key = @transfer_intent_key, block_reason = null, tx_hash = null, updated_at = @now
where business_date = @business_date and status = 'blocked' and block_reason in ('transfer_failed', 'transfer_cancelled');
