-- name: LockRuns :exec
-- Runs one at a time, so run_no and "the previous run" cannot race. Released at commit or rollback.
select pg_advisory_xact_lock(hashtext('recon.run'));

-- name: GetRunByKey :one
select * from recon_runs where idempotency_key = @idempotency_key;

-- name: NextRunNo :one
select (coalesce(max(run_no), 0) + 1)::integer from recon_runs where business_date = @business_date;

-- name: LastRunID :one
-- 0 when there is no run yet.
select coalesce(max(id), 0)::bigint from recon_runs;

-- name: InsertRun :one
insert into recon_runs (business_date, run_no, idempotency_key, block_number, exceptions_opened, created_at)
values (@business_date, @run_no, @idempotency_key, @block_number, @exceptions_opened, @now)
returning id;

-- name: InsertPending :exec
insert into pending_items (run_id, kind, ref, amount_base) values (@run_id, @kind, @ref, @amount_base);

-- name: ListPending :many
select kind, ref, amount_base from pending_items where run_id = @run_id order by kind, ref;

-- name: OpenException :one
-- No row back means the exception was already there, open or resolved.
insert into exceptions (business_date, type, ref, detail, status, opened_at)
values (@business_date, @type, @ref, @detail, 'open', @now)
on conflict (business_date, type, ref) do nothing
returning *;

-- name: GetLatestRun :one
-- The run with the highest run_no for the date; no row when the date has no run.
select * from recon_runs where business_date = @business_date order by run_no desc limit 1;

-- name: ListExceptions :many
-- shortcut: a lifecycle is found as a substring of the detail, so the filter scans the rows the date and status leave;
-- the ops timeline always passes the date. Give exceptions a lifecycle column if it must run without one.
select * from exceptions
where (sqlc.narg('business_date')::date is null or business_date = sqlc.narg('business_date'))
  and (sqlc.narg('status')::text is null or status = sqlc.narg('status'))
  and (sqlc.narg('lifecycle_id')::text is null or strpos(detail, sqlc.narg('lifecycle_id')) > 0)
order by opened_at, id;

-- name: ResolveException :one
-- No row back means the exception is unknown or already resolved.
update exceptions set status = 'resolved', note = @note, resolve_key = @resolve_key, resolved_at = @now
where id = @id and status = 'open'
returning *;

-- name: GetException :one
select * from exceptions where id = @id;
