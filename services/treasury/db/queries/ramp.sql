-- name: InsertRampOrder :exec
-- A concurrent or repeated first call inserts nothing; the caller reads the stored row, whose amount stays the first one.
insert into ramp_orders (intent_key, business_date, amount_minor, status, created_at, updated_at)
values (@intent_key, @business_date, @amount_minor, 'pending', @now, @now)
on conflict (intent_key) do nothing;

-- name: GetRampOrder :one
select * from ramp_orders where intent_key = @intent_key;

-- name: LockRampOrder :one
select * from ramp_orders where intent_key = @intent_key for update;

-- name: AdvanceRampOrder :execrows
-- Zero rows means a retry or a later step got there first.
update ramp_orders set status = @to_status, updated_at = @now where intent_key = @intent_key and status = @from_status;

-- name: CountRampFailure :one
-- One counted provider failure; the third marks the order failed. A final order is left as it is, so a straggling retry
-- never counts past three.
update ramp_orders
set attempts = attempts + 1, status = case when attempts + 1 >= 3 then 'failed' else status end, updated_at = @now
where intent_key = @intent_key and status not in ('failed', 'confirmed')
returning *;

-- name: RearmRampOrder :one
-- An operator's resume count above the stored one re-arms a failed order once; key, amount and nonce stay.
update ramp_orders set status = 'pending', attempts = 0, rearms = @rearm, updated_at = @now
where intent_key = @intent_key and status = 'failed' and rearms < @rearm
returning *;

-- name: SetRampNonce :execrows
-- The provider transfer is planned with its nonce and sent: the order moves from sending to sent.
update ramp_orders set provider_nonce = @provider_nonce, status = 'sent', updated_at = @now
where intent_key = @intent_key and status = 'sending';

-- name: ConfirmRampOrder :one
-- No row means a retry after the commit: ramp.completed is written once.
update ramp_orders set provider_tx_hash = @provider_tx_hash, status = 'confirmed', updated_at = @now
where intent_key = @intent_key and status = 'sent'
returning *;
