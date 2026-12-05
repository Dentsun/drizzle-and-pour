-- name: InsertTransaction :one
-- A conflicting insert first waits for the transaction that holds the conflicting key to commit or roll back,
-- then inserts nothing and returns no row. The conflict has no target, so it covers the reverses index too:
-- a duplicate that reaches that index before the first request commits is absorbed instead of raising.
insert into transactions (idempotency_key, type, business_date, reference, reverses)
values (@idempotency_key, @type, @business_date, @reference, @reverses)
on conflict do nothing
returning id, created_at;

-- name: GetTransactionByKey :one
select id, idempotency_key, type, business_date, reference, reverses, created_at
  from transactions where idempotency_key = @idempotency_key;

-- name: ListEntriesByTransaction :many
-- uuidv7 IDs are monotonic within one inserting session, so id order is the order the entries were posted in.
select a.code, e.direction, e.amount_minor
  from entries e join accounts a on a.id = e.account_id
 where e.transaction_id = @transaction_id
 order by e.id;

-- name: InsertEntry :exec
insert into entries (transaction_id, account_id, direction, amount_minor)
values (@transaction_id, @account_id, @direction, @amount_minor);
