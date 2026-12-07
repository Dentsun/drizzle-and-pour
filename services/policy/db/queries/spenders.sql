-- name: InsertCardSpender :exec
-- A card's first event is complete on its own; a later copy of it must not undo a newer card.updated.
insert into spenders (kind, source_id, account_id, ledger_account_id, pan_hmac, expiry, status, per_txn_limit_minor, daily_limit_minor, blocked_mccs)
values ('card', @source_id, @account_id, @ledger_account_id, @pan_hmac::bytea, @expiry::text, @status, @per_txn_limit_minor, @daily_limit_minor, @blocked_mccs)
on conflict (kind, source_id) do nothing;

-- name: UpsertCardSpender :exec
insert into spenders (kind, source_id, account_id, ledger_account_id, pan_hmac, expiry, status, per_txn_limit_minor, daily_limit_minor, blocked_mccs)
values ('card', @source_id, @account_id, @ledger_account_id, @pan_hmac::bytea, @expiry::text, @status, @per_txn_limit_minor, @daily_limit_minor, @blocked_mccs)
on conflict (kind, source_id) do update
   set account_id = excluded.account_id, ledger_account_id = excluded.ledger_account_id, pan_hmac = excluded.pan_hmac,
       expiry = excluded.expiry, status = excluded.status, per_txn_limit_minor = excluded.per_txn_limit_minor,
       daily_limit_minor = excluded.daily_limit_minor, blocked_mccs = excluded.blocked_mccs, updated_at = now();

-- name: UpsertSubaccountSpender :exec
-- An event that is not newer than the stored version changes nothing. A closed sub-account's event has no card, so the
-- stored card hash and expiry stay.
insert into spenders (kind, source_id, account_id, ledger_account_id, pan_hmac, expiry, status, per_txn_limit_minor, daily_limit_minor,
                      blocked_mccs, allowed_merchants, expires_at, version)
values ('subaccount', @source_id, @account_id, @ledger_account_id, nullif(@pan_hmac::bytea, ''::bytea), nullif(@expiry::text, ''), @status,
        @per_txn_limit_minor, @daily_limit_minor, @blocked_mccs, @allowed_merchants, @expires_at, @version)
on conflict (kind, source_id) do update
   set account_id = excluded.account_id, ledger_account_id = excluded.ledger_account_id,
       pan_hmac = coalesce(excluded.pan_hmac, spenders.pan_hmac), expiry = coalesce(excluded.expiry, spenders.expiry),
       status = excluded.status, per_txn_limit_minor = excluded.per_txn_limit_minor, daily_limit_minor = excluded.daily_limit_minor,
       blocked_mccs = excluded.blocked_mccs, allowed_merchants = excluded.allowed_merchants, expires_at = excluded.expires_at,
       version = excluded.version, updated_at = now()
 where spenders.version < excluded.version;

-- name: GetSpenderByHmac :one
select * from spenders where pan_hmac = @pan_hmac::bytea;
