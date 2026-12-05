-- name: ReserveDaily :one
-- Rule 9 in one statement: the first tap of a day inserts the row only if it fits, a later tap raises the counter only if
-- the sum still fits. No row back means the day's limit would be exceeded and nothing changed.
insert into limit_usage (spender_id, usage_date, used_minor)
select @spender_id::uuid, @usage_date::date, @amount::bigint where @amount::bigint <= @daily_limit::bigint
on conflict (spender_id, usage_date) do update set used_minor = limit_usage.used_minor + @amount::bigint
 where limit_usage.used_minor + @amount::bigint <= @daily_limit::bigint
returning used_minor;

-- name: InsertReservation :exec
insert into reservations (spender_id, lifecycle_id, stan, amount_minor, open_minor, usage_date)
values (@spender_id, @lifecycle_id, @stan, @amount_minor, @amount_minor, @usage_date);

-- name: CountStuckReservations :one
select count(*) from reservations where status = 'reserved' and created_at < @older_than::timestamptz;
