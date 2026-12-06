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
set status = 'running', file_id = null, record_count = 0, run_id = excluded.run_id, updated_at = excluded.updated_at
where settlement_batches.run_id is distinct from excluded.run_id;

-- name: BlockBatch :exec
insert into settlement_batches (business_date, status, run_id, created_at, updated_at)
values (@business_date, 'blocked', @run_id, @now, @now)
on conflict (business_date) do update
set status = 'blocked', run_id = excluded.run_id, updated_at = excluded.updated_at;

-- name: AcceptFileIntoBatch :exec
insert into settlement_batches (business_date, status, file_id, record_count, run_id, created_at, updated_at)
values (@business_date, 'running', @file_id, @record_count, @run_id, @now, @now)
on conflict (business_date) do update
set status = 'running', file_id = excluded.file_id, record_count = excluded.record_count, run_id = excluded.run_id,
    updated_at = excluded.updated_at;

-- name: GetBatch :one
select * from settlement_batches where business_date = @business_date;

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
select r.* from clearing_records r
join clearing_files f on f.id = r.file_id
where f.business_date = @business_date and f.status in ('validated', 'processed')
order by r.seq;

-- name: SumRecords :one
-- The day's money from the records that reached the ledger, and how many records are not settled yet.
select
  count(*)::int                                                                     as record_count,
  count(*) filter (where status = 'pending')::int                                   as pending,
  count(*) filter (where status = 'unknown_card')::int                              as unknown_cards,
  coalesce(sum(amount_minor) filter (where status = 'posted' and kind = 'purchase'), 0)::bigint as purchases_minor,
  coalesce(sum(amount_minor) filter (where status = 'posted' and kind = 'refund'), 0)::bigint   as refunds_minor,
  coalesce(sum(interchange_minor) filter (where status = 'posted'), 0)::bigint                  as interchange_minor
from clearing_records where file_id = @file_id;

-- name: ComputeBatch :execrows
-- No row means the batch is already computed. Writing the file and the count again makes a new run's reset batch whole,
-- as the file was accepted by an earlier run. It says nothing about whether the event went out: MarkFileProcessed does.
insert into settlement_batches (business_date, status, file_id, record_count, run_id, purchases_minor, refunds_minor, interchange_minor, net_minor, created_at, updated_at)
values (@business_date, 'computed', @file_id, @record_count, @run_id, @purchases_minor, @refunds_minor, @interchange_minor,
        @net_minor, @now, @now)
on conflict (business_date) do update
set status = 'computed', file_id = excluded.file_id, record_count = excluded.record_count, run_id = excluded.run_id,
    purchases_minor = excluded.purchases_minor, refunds_minor = excluded.refunds_minor,
    interchange_minor = excluded.interchange_minor, net_minor = excluded.net_minor, updated_at = excluded.updated_at
where settlement_batches.status <> 'computed';
