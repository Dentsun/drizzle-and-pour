-- name: GetAccountByID :one
select id, code, kind, currency from accounts where id = @id;

-- name: InsertHold :one
-- A repeated lifecycle inserts nothing and returns no row (it waits first if the other insert is still open).
insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
values (@account_id, @lifecycle_id, @amount_minor, @amount_minor, 'active', @expires_at)
on conflict (lifecycle_id) do nothing
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: InsertTombstoneHold :one
-- A release that arrived before its authorization. expires_at is database time with no meaning: the row is never active.
insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
values (@account_id, @lifecycle_id, 0, 0, 'reversed', now())
on conflict (lifecycle_id) do nothing
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: GetHoldByLifecycle :one
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds where lifecycle_id = @lifecycle_id;

-- name: LockHoldByLifecycle :one
-- First lock of every hold operation (the hold before its balance row). No key update, so the foreign keys of
-- hold_events rows inserted meanwhile do not queue behind it.
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds where lifecycle_id = @lifecycle_id for no key update;

-- name: GetHoldByEventKey :one
select h.id, h.account_id, h.lifecycle_id, h.authorized_minor, h.captured_minor, h.held_minor, h.status, h.expires_at, h.created_at, h.updated_at
  from hold_events e join holds h on h.id = e.hold_id
 where e.idempotency_key = @idempotency_key;

-- name: InsertHoldEvent :one
-- The idempotency claim. A repeated key inserts nothing and returns no row (it waits first if the other insert is still open).
insert into hold_events (hold_id, idempotency_key, kind, amount_minor)
values (@hold_id, @idempotency_key, @kind, @amount_minor)
on conflict (idempotency_key) do nothing
returning id;

-- name: GetHoldEventByKey :one
select hold_id, kind, amount_minor from hold_events where idempotency_key = @idempotency_key;

-- name: ReserveFunds :execrows
-- One statement is both the funds check and the reservation, so two callers cannot both pass (INV-4).
-- Zero rows affected means available funds are below the amount.
update balances
   set held_minor = held_minor + @amount_minor::bigint, version = version + 1
 where account_id = @account_id and posted_minor - held_minor >= @amount_minor::bigint;

-- name: ReleaseFunds :execrows
update balances
   set held_minor = held_minor - @amount_minor::bigint, version = version + 1
 where account_id = @account_id;

-- name: IncreaseHold :one
update holds
   set authorized_minor = authorized_minor + @amount_minor::bigint, held_minor = held_minor + @amount_minor::bigint, updated_at = now()
 where id = @id and status = 'active'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: DecreaseHold :one
update holds
   set authorized_minor = authorized_minor - @amount_minor::bigint, held_minor = held_minor - @amount_minor::bigint, updated_at = now()
 where id = @id and status = 'active'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: ReverseHold :one
-- INV-6: a hold leaves active exactly once; the guard makes a second final transition touch nothing.
update holds
   set status = 'reversed', held_minor = 0, updated_at = now()
 where id = @id and status = 'active'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;
