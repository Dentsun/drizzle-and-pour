-- name: SeedNonce :exec
-- The first use of an address seeds its counter from the chain; a concurrent seed waits on the key and does nothing.
insert into nonces (address, next_nonce, updated_at) values (@address, @next_nonce, @now)
on conflict (address) do nothing;

-- name: LockNonce :one
select next_nonce from nonces where address = @address for update;

-- name: SetNextNonce :exec
update nonces set next_nonce = @next_nonce, updated_at = @now where address = @address;

-- name: GetTransfer :one
select * from transfers where intent_key = @intent_key;

-- name: InsertTransfer :one
insert into transfers (intent_key, kind, from_address, to_address, amount_base, nonce, call_to, call_data, gas_limit,
                       status, created_at, updated_at)
values (@intent_key, @kind, @from_address, @to_address, @amount_base, @nonce, @call_to, @call_data, @gas_limit,
        'intent', @now, @now)
returning *;

-- name: InsertCancel :exec
-- A retry of Refuse after its commit finds the row already there.
insert into transfers (intent_key, kind, from_address, to_address, amount_base, nonce, call_to, call_data, gas_limit,
                       status, created_at, updated_at)
values (@intent_key, 'cancel', @address, @address, 0, @nonce, @address, ''::bytea, @gas_limit, 'intent', @now, @now)
on conflict (intent_key) do nothing;

-- name: GetAttempt :one
select * from transfer_attempts where intent_key = @intent_key and attempt = @attempt;

-- name: ListAttempts :many
select * from transfer_attempts where intent_key = @intent_key order by attempt;

-- name: InsertAttempt :exec
insert into transfer_attempts (intent_key, attempt, raw_tx, tx_hash, max_fee_per_gas, max_priority_fee_per_gas,
                               created_at)
values (@intent_key, @attempt, @raw_tx, @tx_hash, @max_fee_per_gas, @max_priority_fee_per_gas, @now)
on conflict (intent_key, attempt) do nothing;

-- name: SetTxHash :exec
update transfers set tx_hash = @tx_hash, updated_at = @now
where intent_key = @intent_key and status in ('intent', 'submitted');

-- name: MarkAttemptSubmitted :exec
-- Only the first send counts: a stuck transfer is measured from it, and a resend does not reset it.
update transfer_attempts set submitted_at = @now
where intent_key = @intent_key and attempt = @attempt and submitted_at is null;

-- name: MarkSubmitted :exec
update transfers set status = 'submitted', updated_at = @now where intent_key = @intent_key and status = 'intent';

-- name: RecordMined :exec
update transfers set confirmations = @confirmations, block_number = @block_number, tx_hash = @tx_hash, updated_at = @now
where intent_key = @intent_key and status in ('intent', 'submitted');

-- name: Finish :one
-- Every final status leaves only from intent or submitted, so a retried activity changes nothing, returns no row and
-- publishes no second event.
update transfers set status = @status, updated_at = @now
where intent_key = @intent_key and status in ('intent', 'submitted')
returning *;
