-- name: LockOpenReservation :one
select id, spender_id, open_minor, usage_date from reservations
 where lifecycle_id = $1 and stan = $2 and status = 'reserved'
 for update;

-- name: LockOpenReservationsOfLifecycle :many
-- Oldest first: a reservation whose hold is still being placed is the newest, and a release only ever covers held money.
select id, spender_id, open_minor, usage_date from reservations
 where lifecycle_id = $1 and status = 'reserved'
 order by id
 for update;

-- name: SettleReservation :execrows
-- Every transition says where status = 'reserved' (INV-6 style): a reservation ends once, whichever route gets there first.
update reservations
   set open_minor = open_minor - @amount::bigint,
       status = case when open_minor - @amount::bigint = 0 then @final::text else 'reserved' end,
       updated_at = now()
 where id = @id and status = 'reserved' and open_minor >= @amount::bigint;

-- name: LowerUsage :execrows
update limit_usage set used_minor = used_minor - @amount::bigint
 where spender_id = @spender_id and usage_date = @usage_date and used_minor >= @amount::bigint;
