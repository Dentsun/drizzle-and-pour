-- name: NextLifecycleID :one
select nextval('lifecycle_id_seq')::bigint;

-- name: NextSTAN :one
select nextval('stan_seq')::bigint;

-- name: GetMerchant :one
select * from merchants where merchant_id = @merchant_id;

-- name: InsertAuthorization :exec
insert into authorizations (lifecycle_id, pan, expiry, merchant_id, amount_minor, currency, auth_type, acquirer_id, stan,
                            transmitted_at, status, created_at, updated_at)
values (@lifecycle_id, @pan, @expiry, @merchant_id, @amount_minor, @currency, @auth_type, @acquirer_id, @stan,
        @transmitted_at, 'sent', @now, @now);

-- name: GetAuthorization :one
select * from authorizations where lifecycle_id = @lifecycle_id;

-- name: AnswerAuthorization :exec
update authorizations
set status = 'answered', response_code = @response_code::text, approval_code = sqlc.narg('approval_code')::text, updated_at = @now
where lifecycle_id = @lifecycle_id and status in ('sent', 'answered');

-- name: TimeOutAuthorization :exec
update authorizations set status = 'timed_out', updated_at = @now where lifecycle_id = @lifecycle_id and status = 'sent';

-- name: InsertReversal :exec
insert into reversals (lifecycle_id, stan, transmitted_at, new_total_minor, reason, status, created_at, updated_at)
values (@lifecycle_id, @stan, @transmitted_at, sqlc.narg('new_total_minor'), @reason, 'sent', @now, @now);

-- name: AnswerReversal :exec
update reversals set status = 'answered', response_code = @response_code::text, updated_at = @now
where lifecycle_id = @lifecycle_id and stan = @stan and status = 'sent';

-- name: LeaveReversalUnanswered :exec
update reversals set status = 'unanswered', updated_at = @now
where lifecycle_id = @lifecycle_id and stan = @stan and status = 'sent';

-- name: ClaimReply :one
-- No row back means the key already exists.
insert into idempotency_replies (scope, key, fingerprint, claimed_at) values (@scope, @key, @fingerprint, @now)
on conflict (scope, key) do nothing
returning key;

-- name: GetReply :one
select * from idempotency_replies where scope = @scope and key = @key;

-- name: StoreReply :exec
update idempotency_replies set status_code = @status_code, body = @body where scope = @scope and key = @key;

-- name: DropClaim :exec
delete from idempotency_replies where scope = @scope and key = @key and status_code is null;

-- name: TakeOverClaim :one
update idempotency_replies set claimed_at = @now
where scope = @scope and key = @key and status_code is null and claimed_at <= @cutoff
returning key;
