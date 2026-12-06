-- name: ClaimIdempotencyKey :one
-- Waits while another open transaction holds the same key. No row back means the key is already stored.
insert into idempotency_keys (key, fingerprint) values (@key, @fingerprint)
on conflict (key) do nothing
returning key;

-- name: GetIdempotencyKey :one
select fingerprint, status_code, reply from idempotency_keys where key = @key;

-- name: StoreIdempotentReply :exec
update idempotency_keys set status_code = @status_code, reply = @reply where key = @key;
