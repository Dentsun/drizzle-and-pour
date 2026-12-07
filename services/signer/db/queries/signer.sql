-- name: Lock :exec
-- Serializes the requests for one label or idempotency key until the transaction ends.
select pg_advisory_xact_lock(hashtextextended(@name::text, 0));

-- name: GetKey :one
select label, address, purpose from keys where label = $1;

-- name: InsertKey :exec
insert into keys (label, address, purpose, created_at) values ($1, $2, $3, $4);

-- name: TreasuryAddress :one
select address from keys where purpose = 'treasury';

-- name: GetSignLog :one
select method, request, response, reason from sign_log where idempotency_key = $1;

-- name: InsertSignLog :exec
insert into sign_log (idempotency_key, method, key_label, request, response, reason, created_at)
values ($1, $2, $3, $4, $5, $6, $7);

-- name: DeleteOtherRecipients :exec
delete from allow_list where address <> all(@addresses::text[]);

-- name: AddRecipients :exec
insert into allow_list (address, added_at) select unnest(@addresses::text[]), @added_at::timestamptz on conflict do nothing;
