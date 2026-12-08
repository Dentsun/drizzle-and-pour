-- name: InsertHold :one
-- A repeated lifecycle inserts nothing and returns no row (it waits first if the other insert is still open).
insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
values (@account_id, @lifecycle_id, @amount_minor, @amount_minor, 'active', @expires_at)
on conflict (lifecycle_id) do nothing
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: InsertTombstoneHold :one
-- A release that arrived before its authorization: reversed for a base release, pending for an increment void.
-- expires_at is database time with no meaning: a pending row gets the real one when the base authorization takes it over.
insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
values (@account_id, @lifecycle_id, 0, 0, @status, now())
on conflict (lifecycle_id) do nothing
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: ActivatePendingHold :one
-- The base authorization lands on the row an earlier increment void left. A row that is no longer pending (taken over or
-- reversed by a call that committed first) is not touched.
update holds
   set account_id = @account_id, authorized_minor = @amount_minor, held_minor = @amount_minor, status = 'active',
       expires_at = @expires_at, updated_at = now()
 where lifecycle_id = @lifecycle_id and status = 'pending'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: GetHoldByLifecycle :one
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds where lifecycle_id = @lifecycle_id;

-- name: LockHoldByLifecycle :one
-- First lock of every hold operation (the hold before its balance row). No key update is the mode the later UPDATE
-- of the hold takes anyway, since no key column changes.
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds where lifecycle_id = @lifecycle_id for no key update;

-- name: InsertHoldEvent :one
-- The idempotency claim. A repeated key inserts nothing and returns no row (it waits first if the other insert is still open).
insert into hold_events (hold_id, idempotency_key, kind, amount_minor)
values (@hold_id, @idempotency_key, @kind, @amount_minor)
on conflict (idempotency_key) do nothing
returning id;

-- name: InsertIncrementVoid :one
-- The idempotency claim of a void. voids_key names the increment this row is the first void of (ADR 0037); a later void
-- of the same increment passes NULL. The arbiter is the key alone, so a clash on the voids_key index is an error.
insert into hold_events (hold_id, idempotency_key, kind, amount_minor, voids_key)
values (@hold_id, @idempotency_key, 'reverse', @amount_minor, sqlc.narg('voids_key'))
on conflict (idempotency_key) do nothing
returning id;

-- name: IncrementVoided :one
select exists (select 1 from hold_events where hold_id = @hold_id and voids_key = @voids_key::text);

-- name: GetHoldEventByKey :one
select hold_id, kind, amount_minor from hold_events where idempotency_key = @idempotency_key;

-- name: ReserveFunds :execrows
-- One statement is both the funds check and the reservation, so two callers cannot both pass (INV-4).
-- Zero rows affected means available funds are below the amount.
update balances
   set held_minor = held_minor + @amount_minor::bigint, version = version + 1
 where account_id = @account_id and posted_minor - held_minor >= @amount_minor::bigint;

-- name: ReleaseFunds :exec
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
-- INV-6: a hold leaves active (or pending) exactly once; the guard makes a second final transition touch nothing.
update holds
   set status = 'reversed', held_minor = 0, updated_at = now()
 where id = @id and status in ('active', 'pending')
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: CaptureActiveHold :one
-- INV-6: a capture changes only an active hold. release_minor is computed from the locked row, so held_minor stays >= 0.
update holds
   set captured_minor = captured_minor + @amount_minor::bigint,
       held_minor = held_minor - @release_minor::bigint,
       status = case when @final::boolean then 'captured' else status end,
       updated_at = now()
 where id = @id and status = 'active'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;

-- name: ListExpirableHoldIDs :many
-- One page of active holds past as_of, by ID. Paging by ID (not re-reading from the start) means a hold that
-- stays active, for whatever reason, cannot make the caller's loop run forever.
select id from holds
 where status = 'active' and expires_at <= @as_of and id > @after
 order by id
 limit @page_size::int;

-- name: LockExpirableHold :one
-- Locks the hold and re-checks, in one statement, that it is still active and past as_of: a capture or release
-- that committed first leaves no row.
select id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
  from holds where id = @id and status = 'active' and expires_at <= @as_of for no key update;

-- name: ExpireActiveHold :one
-- INV-6: a hold leaves active exactly once; the guard makes a second final transition touch nothing.
update holds
   set status = 'expired', held_minor = 0, updated_at = now()
 where id = @id and status = 'active'
returning id, account_id, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at;
