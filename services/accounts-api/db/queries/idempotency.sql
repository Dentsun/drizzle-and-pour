-- name: ClaimIdempotencyKey :one
-- Waits while another open transaction holds the same key. No row back means the key is already stored.
insert into idempotency_keys (scope, key, fingerprint) values (@scope, @key, @fingerprint)
on conflict (scope, key) do nothing
returning key;

-- name: GetIdempotencyKey :one
select fingerprint, status_code, reply from idempotency_keys where scope = @scope and key = @key;

-- name: StoreIdempotentReply :exec
update idempotency_keys set status_code = @status_code, reply = @reply where scope = @scope and key = @key;
