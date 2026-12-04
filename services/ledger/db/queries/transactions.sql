-- name: InsertTransaction :one
insert into transactions (idempotency_key, type, business_date, reference, reverses)
values (@idempotency_key, @type, @business_date, @reference, @reverses)
returning id, created_at;

-- name: InsertEntry :exec
insert into entries (transaction_id, account_id, direction, amount_minor)
values (@transaction_id, @account_id, @direction, @amount_minor);
