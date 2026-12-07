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
-- Only signed attempts: one without raw_tx was never sent.
select * from transfer_attempts where intent_key = @intent_key and raw_tx is not null order by attempt;

-- name: InsertAttempt :exec
-- The fees are fixed before the signer is asked; a retry keeps the first row's.
insert into transfer_attempts (intent_key, attempt, max_fee_per_gas, max_priority_fee_per_gas, created_at)
values (@intent_key, @attempt, @max_fee_per_gas, @max_priority_fee_per_gas, @now)
on conflict (intent_key, attempt) do nothing;

-- name: SetSigned :exec
update transfer_attempts set raw_tx = @raw_tx, tx_hash = @tx_hash
where intent_key = @intent_key and attempt = @attempt and raw_tx is null;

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

-- name: ClearMined :exec
-- A reorg took the receipt away: the transfer has no confirmations until it is mined again.
update transfers set confirmations = 0, block_number = null, updated_at = @now
where intent_key = @intent_key and status in ('intent', 'submitted') and (confirmations <> 0 or block_number is not null);

-- name: NonceSeeded :one
select exists (select 1 from nonces where address = @address);

-- name: Finish :one
-- Every final status leaves only from intent or submitted, so a retried activity changes nothing, returns no row and
-- publishes no second event.
update transfers set status = @status, updated_at = @now
where intent_key = @intent_key and status in ('intent', 'submitted')
returning *;

-- name: CountOpenSettlements :one
-- The settlement intents of one business date that can still confirm: every one but failed and cancelled.
select count(*)::int from transfers
where kind = 'settlement' and (intent_key = @first_key::text or intent_key like @first_key::text || ':%')
  and status not in ('failed', 'cancelled');

-- name: MoveStatus :one
-- An operator's recovery moves a transfer from one named status to the next; no row back means another call already
-- moved it. A confirmation also writes the mined hash, block and confirmations.
update transfers
set status = @to_status, tx_hash = coalesce(sqlc.narg('tx_hash'), tx_hash),
    block_number = coalesce(sqlc.narg('block_number'), block_number),
    confirmations = coalesce(sqlc.narg('confirmations'), confirmations), updated_at = @now
where intent_key = @intent_key and status = @from_status
returning *;
