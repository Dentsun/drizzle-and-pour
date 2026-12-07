-- name: SubaccountIDByLedgerAccount :one
-- No row means a main-account card: the event's ledger account is not a sub-account's.
select id from subaccounts where ledger_account_id = @ledger_account_id;

-- name: InsertLabel :one
-- No row back means the lifecycle was seen before: an incremental authorization shares its base authorization's label.
insert into transaction_labels (lifecycle_id, merchant_name, subaccount_id)
values (@lifecycle_id, @merchant_name, sqlc.narg('subaccount_id'))
on conflict (lifecycle_id) do nothing
returning lifecycle_id;

-- name: TouchActivity :exec
-- An increment on a later day adds a row with no new transaction; greatest keeps last-used right for an event that
-- arrives out of order.
insert into subaccount_activity (subaccount_id, day, transactions, last_used_at)
values (@subaccount_id, @day, @new_transactions, @at)
on conflict (subaccount_id, day) do update
   set transactions = subaccount_activity.transactions + excluded.transactions,
       last_used_at = greatest(subaccount_activity.last_used_at, excluded.last_used_at);

-- name: LabelsForLifecycles :many
select lifecycle_id, merchant_name from transaction_labels where lifecycle_id = any(@ids::text[]);
