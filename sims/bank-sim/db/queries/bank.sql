-- name: InsertTransfer :one
-- No row back means the Idempotency-Key already exists.
insert into transfers (id, idempotency_key, account_id, amount_minor, created_at)
values (@id, @idempotency_key, @account_id, @amount_minor, @now)
on conflict (idempotency_key) do nothing
returning *;

-- name: GetTransferByKey :one
select * from transfers where idempotency_key = @idempotency_key;

-- name: GetTransfer :one
select * from transfers where id = @id;

-- name: InsertReturn :one
-- No row back means the return_id or the transfer already has a return.
insert into returns (return_id, transfer_id, amount_minor, created_at)
values (@return_id, @transfer_id, @amount_minor, @now)
on conflict do nothing
returning *;

-- name: GetReturn :one
select * from returns where return_id = @return_id;

-- name: LockBalance :exec
-- Debits take this first, so two debits for different keys cannot both pass the balance check.
select pg_advisory_xact_lock(9161);

-- name: GetDebitByKey :one
select * from debits where idempotency_key = @idempotency_key;

-- name: InsertDebit :one
insert into debits (id, idempotency_key, amount_minor, created_at)
values (@id, @idempotency_key, @amount_minor, @now)
returning *;

-- name: Balance :one
select (
  coalesce((select sum(amount_minor) from transfers), 0)
  - coalesce((select sum(amount_minor) from returns), 0)
  - coalesce((select sum(amount_minor) from debits), 0)
)::bigint as balance;

-- name: ClosingBalance :one
-- The balance after every entry recorded before @before.
select (
  coalesce((select sum(t.amount_minor) from transfers t where t.created_at < @before), 0)
  - coalesce((select sum(r.amount_minor) from returns r where r.created_at < @before), 0)
  - coalesce((select sum(d.amount_minor) from debits d where d.created_at < @before), 0)
)::bigint as balance;

-- name: StatementEntries :many
select id, kind, amount_minor, ref, created_at from statement_entries
where created_at >= @from_time and created_at < @before
order by created_at, id;

-- name: InsertDelivery :exec
insert into webhook_deliveries (ref, body, status, next_attempt_at, created_at, updated_at)
values (@ref, @body, 'pending', @now, @now, @now);

-- name: DeliveryStatus :one
select status from webhook_deliveries where ref = @ref;

-- name: DueDeliveries :many
select * from webhook_deliveries where status = 'pending' and next_attempt_at <= @now order by id limit 50;

-- name: MarkDelivered :exec
update webhook_deliveries set status = 'delivered', attempts = attempts + 1, last_error = null, updated_at = @now where id = @id;

-- name: RetryDelivery :exec
update webhook_deliveries
set attempts = attempts + 1, next_attempt_at = @next_attempt_at, last_error = @last_error::text, updated_at = @now
where id = @id;

-- name: FailDelivery :exec
update webhook_deliveries set status = 'failed', attempts = attempts + 1, last_error = @last_error::text, updated_at = @now where id = @id;

-- name: GetFaults :one
select slow_ms, duplicate_webhook, debit_failures from faults;

-- name: PutFaults :one
update faults set slow_ms = @slow_ms, duplicate_webhook = @duplicate_webhook, debit_failures = @debit_failures
returning slow_ms, duplicate_webhook, debit_failures;

-- name: ConsumeDebitFailure :one
-- No row back means no failure is pending.
update faults set debit_failures = debit_failures - 1 where debit_failures > 0 returning debit_failures;
