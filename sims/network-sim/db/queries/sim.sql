-- name: NextLifecycleID :one
select nextval('lifecycle_id_seq')::bigint;

-- name: NextSTAN :one
select nextval('stan_seq')::bigint;

-- name: GetMerchant :one
select * from merchants where merchant_id = @merchant_id;

-- name: InsertAuthorization :exec
insert into authorizations (lifecycle_id, pan, expiry, merchant_id, amount_minor, currency, auth_type, acquirer_id, stan,
                            transmitted_at, business_date, presence, status, created_at, updated_at)
values (@lifecycle_id, @pan, @expiry, @merchant_id, @amount_minor, @currency, @auth_type, @acquirer_id, @stan,
        @transmitted_at, @business_date, @presence, 'sent', @now, @now);

-- name: GetAuthorization :one
select * from authorizations where lifecycle_id = @lifecycle_id;

-- name: AnswerAuthorization :exec
update authorizations
set status = 'answered', response_code = @response_code::text, approval_code = sqlc.narg('approval_code')::text, updated_at = @now
where lifecycle_id = @lifecycle_id and status in ('sent', 'answered');

-- name: TimeOutAuthorization :exec
update authorizations set status = 'timed_out', updated_at = @now where lifecycle_id = @lifecycle_id and status = 'sent';

-- name: InsertReversal :exec
insert into reversals (lifecycle_id, stan, transmitted_at, new_total_minor, reason, status, created_at, updated_at)
values (@lifecycle_id, @stan, @transmitted_at, sqlc.narg('new_total_minor'), @reason, 'sent', @now, @now);

-- name: AnswerReversal :exec
update reversals set status = 'answered', response_code = @response_code::text, updated_at = @now
where lifecycle_id = @lifecycle_id and stan = @stan and status = 'sent';

-- name: LeaveReversalUnanswered :exec
update reversals set status = 'unanswered', updated_at = @now
where lifecycle_id = @lifecycle_id and stan = @stan and status = 'sent';

-- name: ClaimReply :one
-- No row back means the key already exists.
insert into idempotency_replies (scope, key, fingerprint, claimed_at, expires_at) values (@scope, @key, @fingerprint, @now, sqlc.narg('expires_at'))
on conflict (scope, key) do nothing
returning key;

-- name: GetReply :one
select * from idempotency_replies where scope = @scope and key = @key;

-- name: StoreReply :exec
update idempotency_replies set status_code = @status_code, body = @body where scope = @scope and key = @key;

-- name: DropClaim :exec
delete from idempotency_replies where scope = @scope and key = @key and status_code is null;

-- name: TakeOverClaim :one
update idempotency_replies set claimed_at = @now, fingerprint = @fingerprint, expires_at = sqlc.narg('expires_at')
where scope = @scope and key = @key and status_code is null and claimed_at <= @cutoff
returning key;

-- name: SweepExpiredReplies :exec
delete from idempotency_replies where status_code is not null and expires_at is not null and expires_at <= @now;

-- name: FindMerchantByKeyHash :one
select * from merchants where api_key_hash = @key_hash;

-- name: ClearMerchantKeys :exec
update merchants set api_key_hash = null where api_key_hash is not null;

-- name: SetMerchantKey :execrows
update merchants set api_key_hash = @key_hash where merchant_id = @merchant_id;

-- name: InsertPaymentToken :exec
insert into payment_tokens (token_hash, pan, expiry, merchant_id, checkout_session_id, max_amount_minor, currency, expires_at, created_at)
values (@token_hash, @pan, @expiry, @merchant_id, @checkout_session_id, @max_amount_minor, @currency, @expires_at, @now);

-- name: SpendPaymentToken :one
-- One conditional update checks every bound and spends the token, so two requests for one token cannot both win.
update payment_tokens set used_at = @now
 where token_hash = @token_hash and used_at is null and expires_at > @now and merchant_id = @merchant_id
   and checkout_session_id = @checkout_session_id and currency = @currency and max_amount_minor >= @amount_minor
returning pan, expiry;

-- name: StoreTokenRequest :exec
update authorizations set request = @request, token_hash = @token_hash, call_hash = @call_hash
 where lifecycle_id = @lifecycle_id;

-- name: GetTokenAuthorization :one
select * from authorizations where token_hash = @token_hash and call_hash = @call_hash;

-- name: GetPaymentToken :one
select * from payment_tokens where token_hash = @token_hash;

-- name: GetOpenDate :one
select open_date from business_date;

-- name: SeedBusinessDate :exec
insert into business_date (open_date) values (@open_date) on conflict (id) do nothing;

-- name: LockBusinessDate :one
-- The cut and every queued record take this row's lock, one at a time.
select open_date, next_seq from business_date for update;

-- name: NextRecordSeq :one
-- Locks the row and hands out the next record number of the open date.
update business_date set next_seq = next_seq + 1 returning open_date, (next_seq - 1)::integer as seq;

-- name: AdvanceBusinessDate :exec
update business_date set open_date = open_date + 1, next_seq = 1;

-- name: GetRecordBySource :one
select * from clearing_records where source = @source;

-- name: InsertClearingRecord :one
insert into clearing_records (business_date, seq, source, lifecycle_id, kind, pan, amount_minor, currency, final, mcc, merchant, approval_code, created_at)
values (@business_date, @seq, @source, @lifecycle_id, @kind, @pan, @amount_minor, @currency, @final, @mcc, @merchant, sqlc.narg('approval_code'), @now)
returning id;

-- name: ListRecordsForDate :many
-- Each record with its authorization's entry mode. A force post has no authorization and is priced as card present.
select r.*, coalesce(a.presence, '071')::text as presence
from clearing_records r left join authorizations a on a.lifecycle_id = r.lifecycle_id
where r.business_date = @business_date order by r.seq;

-- name: LifecycleTotals :one
select coalesce(sum(amount_minor) filter (where kind = 'purchase'), 0)::bigint as captured_minor,
       coalesce(sum(amount_minor) filter (where kind = 'refund'), 0)::bigint as refunded_minor,
       coalesce(bool_or(final) filter (where kind = 'purchase'), false)::boolean as finalized
from clearing_records where lifecycle_id = @lifecycle_id;

-- name: PriorLifecycleInterchange :many
-- For each lifecycle with a refund on the date, its totals over the earlier dates' records. Filtered by date, not by a
-- stored interchange: a row cut before interchange was stored counts its amount and 0 interchange.
select lifecycle_id,
       coalesce(sum(amount_minor) filter (where kind = 'purchase'), 0)::bigint as captured_minor,
       coalesce(sum(coalesce(interchange_minor, 0)) filter (where kind = 'purchase'), 0)::bigint as earned_minor,
       coalesce(sum(amount_minor) filter (where kind = 'refund'), 0)::bigint as refunded_minor,
       coalesce(sum(coalesce(interchange_minor, 0)) filter (where kind = 'refund'), 0)::bigint as taken_back_minor
from clearing_records p
where p.business_date < @business_date
  and p.lifecycle_id in (select d.lifecycle_id from clearing_records d where d.business_date = @business_date and d.kind = 'refund')
group by p.lifecycle_id;

-- name: SetRecordInterchange :execrows
-- Stores each cut record's interchange once: a record already priced is never priced again.
update clearing_records r set interchange_minor = u.fee
from (select unnest(@ids::bigint[]) as id, unnest(@fees::bigint[]) as fee) u
where r.id = u.id and r.interchange_minor is null;

-- name: StandingReversals :many
-- Approved reversals, and those still on the wire: the issuer may approve one after a capture has checked.
select new_total_minor from reversals
where lifecycle_id = @lifecycle_id and (status = 'sent' or (status = 'answered' and response_code = '00'));

-- name: InsertClearingFile :exec
insert into clearing_files (business_date, source, bytes, sha256, record_count, purchases_minor, refunds_minor, interchange_minor, net_minor, created_at)
values (@business_date, @source, @bytes, @sha256, @record_count, @purchases_minor, @refunds_minor, @interchange_minor, @net_minor, @now);

-- name: GetClearingFile :one
select * from clearing_files where business_date = @business_date;

-- name: GetClearingFileBySource :one
select * from clearing_files where source = @source;

-- name: LockSettlementScan :one
-- Takes the cursor's row lock, so one poller scans at a time.
select next_block from settlement_scan for update;

-- name: SetSettlementScan :exec
update settlement_scan set next_block = @next_block;

-- name: InsertSettlement :exec
insert into settlements (tx_hash, log_index, block_number, amount_base, created_at)
values (@tx_hash, @log_index, @block_number, @amount_base, @now)
on conflict (tx_hash, log_index) do nothing;

-- name: ListUnmatchedSettlements :many
select id from settlements where business_date is null order by id;

-- name: MatchSettlement :exec
-- Marks the oldest closed day with no payment yet whose net, in base units, is this log's amount. A zero net is never
-- matched: a zero log would pay every empty day.
update settlements s set business_date = (
  select f.business_date from clearing_files f
  where f.net_minor > 0 and f.net_minor * 10000 = s.amount_base
    and not exists (select 1 from settlements o where o.business_date = f.business_date)
  order by f.business_date limit 1)
where s.id = @id and s.business_date is null;

-- name: GetSettlementStatus :one
select f.net_minor, coalesce(s.tx_hash, '')::text as tx_hash
from clearing_files f left join settlements s on s.business_date = f.business_date
where f.business_date = @business_date;

-- name: ClearMerchantOrigins :exec
update merchants set allowed_origins = '{}' where allowed_origins <> '{}';

-- name: SetMerchantOrigins :execrows
update merchants set allowed_origins = @origins::text[] where merchant_id = @merchant_id;

-- name: MerchantAllowsOrigin :one
select exists (select 1 from merchants where merchant_id = @merchant_id and allowed_origins @> array[@origin::text]);

-- name: AnyMerchantAllowsOrigin :one
select exists (select 1 from merchants where allowed_origins @> array[@origin::text]);

-- name: LockPayouts :exec
-- Serializes the payers of every network-sim process until the transaction ends.
select pg_advisory_xact_lock(hashtextextended('network-sim:payouts', 0));

-- name: ListDuePayouts :many
-- Each merchant's share of every settled day it has no payout for yet. A record belongs to the merchant of its
-- authorization, so a force post (no authorization) pays no one. Interchange is the purchases' fees less the refunds'
-- take-backs; a record cut before interchange was stored counts 0.
select r.business_date, a.merchant_id,
       coalesce(sum(r.amount_minor) filter (where r.kind = 'purchase'), 0)::bigint as captures_minor,
       coalesce(sum(r.amount_minor) filter (where r.kind = 'refund'), 0)::bigint as refunds_minor,
       (coalesce(sum(coalesce(r.interchange_minor, 0)) filter (where r.kind = 'purchase'), 0)
        - coalesce(sum(coalesce(r.interchange_minor, 0)) filter (where r.kind = 'refund'), 0))::bigint as interchange_minor
from clearing_records r
join authorizations a on a.lifecycle_id = r.lifecycle_id
join settlements s on s.business_date = r.business_date
where not exists (select 1 from payouts p where p.merchant_id = a.merchant_id and p.business_date = r.business_date)
group by r.business_date, a.merchant_id
order by r.business_date, a.merchant_id;

-- name: NextPayoutNonce :one
select coalesce(max(nonce) + 1, 0)::bigint from payouts;

-- name: InsertPayout :execrows
insert into payouts (merchant_id, business_date, currency, captures_minor, refunds_minor, interchange_minor, fee_minor,
                     payout_minor, status, payout_address, nonce, tx_hash, raw_tx, created_at, updated_at)
values (@merchant_id, @business_date, @currency, @captures_minor, @refunds_minor, @interchange_minor, @fee_minor,
        @payout_minor, @status, sqlc.narg('payout_address'), sqlc.narg('nonce'), sqlc.narg('tx_hash'), sqlc.narg('raw_tx'), @now, @now)
on conflict (merchant_id, business_date) do nothing;

-- name: ListOpenPayouts :many
select * from payouts where status in ('pending', 'sent') order by nonce;

-- name: MarkPayoutSent :exec
update payouts set status = 'sent', updated_at = @now
where merchant_id = @merchant_id and business_date = @business_date and status = 'pending';

-- name: FinishPayout :exec
update payouts set status = @status, block_number = @block_number, updated_at = @now
where merchant_id = @merchant_id and business_date = @business_date and status in ('pending', 'sent');

-- name: ListMerchantPayouts :many
select * from payouts
where merchant_id = @merchant_id and business_date between @from_date and @to_date
order by business_date;

-- name: ListPayoutLifecycles :many
-- The merchant's clearing records over the dates, in file order; the payout of each date lists their lifecycle IDs.
select r.business_date, r.lifecycle_id, r.kind
from clearing_records r join authorizations a on a.lifecycle_id = r.lifecycle_id
where a.merchant_id = @merchant_id and r.business_date between @from_date and @to_date
order by r.business_date, r.seq;

-- name: ListLifecyclePayouts :many
-- Every payout of a day on which the lifecycle has a record cleared for the payout's merchant: a purchase's day, and the
-- day of each refund after it.
select p.* from payouts p
where exists (select 1 from clearing_records r join authorizations a on a.lifecycle_id = r.lifecycle_id
              where r.lifecycle_id = @lifecycle_id and a.merchant_id = p.merchant_id and r.business_date = p.business_date)
order by p.business_date, p.merchant_id;
