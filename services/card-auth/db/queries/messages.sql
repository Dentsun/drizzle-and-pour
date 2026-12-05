-- name: ClaimMessage :one
-- No row back means the key already exists.
insert into auth_messages (dedupe_key, kind, lifecycle_id, stan, amount_minor, new_total_minor, status, created_at, updated_at)
values (@dedupe_key, @kind, @lifecycle_id, @stan, @amount_minor, sqlc.narg('new_total_minor'), 'in_flight', @now, @now)
on conflict (dedupe_key) do nothing
returning dedupe_key;

-- name: GetMessage :one
select * from auth_messages where dedupe_key = @dedupe_key;

-- name: TakeOverMessage :one
update auth_messages set created_at = @now, updated_at = @now
where dedupe_key = @dedupe_key and status = 'in_flight' and created_at <= @cutoff
returning dedupe_key;

-- name: CompleteMessage :one
update auth_messages
set status = 'done', response_code = @response_code::text, approval_code = sqlc.narg('approval_code')::text,
    hold_id = sqlc.narg('hold_id')::text, account_id = sqlc.narg('account_id')::text,
    ledger_account_id = sqlc.narg('ledger_account_id')::text, updated_at = @now
where dedupe_key = @dedupe_key and status = 'in_flight'
returning *;

-- name: CompleteReversal :one
update auth_messages
set status = 'done', response_code = '00', amount_minor = @amount_minor, account_id = sqlc.narg('account_id')::text,
    ledger_account_id = sqlc.narg('ledger_account_id')::text, updated_at = @now
where dedupe_key = @dedupe_key and status = 'in_flight'
returning *;

-- name: MarkVoidPending :execrows
update auth_messages set status = 'void_pending', response_code = '91', updated_at = @now
where dedupe_key = @dedupe_key and status = 'in_flight';

-- name: NextVoidPending :one
select * from auth_messages where status = 'void_pending' order by updated_at limit 1 for update skip locked;

-- name: MarkVoided :execrows
update auth_messages set status = 'voided', updated_at = @now where dedupe_key = @dedupe_key and status = 'void_pending';

-- name: BumpVoidPending :exec
update auth_messages set updated_at = @now where dedupe_key = @dedupe_key and status = 'void_pending';

-- name: CountVoidPending :one
select count(*) from auth_messages where status = 'void_pending';

-- name: LifecycleHeld :one
-- The running total of a lifecycle: approved authorizations and increments minus what reversals released.
select coalesce(sum(case when kind = 'reversal' then -amount_minor else amount_minor end), 0)::bigint
from auth_messages where lifecycle_id = @lifecycle_id and status = 'done' and response_code = '00';

-- name: ApprovedAccount :one
select account_id, ledger_account_id from auth_messages
where lifecycle_id = @lifecycle_id and kind in ('auth', 'increment') and status = 'done' and response_code = '00'
order by created_at limit 1;
