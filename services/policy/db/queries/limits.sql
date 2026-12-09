-- name: ReserveDailyAndDecide :one
-- Rule 9 and the decision in one statement, the last before the commit, so the spender's limit_usage row (where taps
-- on one card queue) is held for the commit alone. The first tap of a day inserts the row only if it fits, a later tap
-- raises the counter only if the sum still fits. The reservation is inserted only when the counter moved, after it
-- (ADR 0045's lock order), and the decision records which: no change at all means the day's limit would be exceeded.
with usage as (
  insert into limit_usage (spender_id, usage_date, used_minor)
  select @spender_id::uuid, @usage_date::date, @amount::bigint where @amount::bigint <= @daily_limit::bigint
  on conflict (spender_id, usage_date) do update set used_minor = limit_usage.used_minor + @amount::bigint
   where limit_usage.used_minor + @amount::bigint <= @daily_limit::bigint
  returning spender_id
), reserved as (
  insert into reservations (spender_id, lifecycle_id, stan, amount_minor, open_minor, usage_date)
  select spender_id, @lifecycle_id::text, @stan::text, @amount::bigint, @amount::bigint, @usage_date::date from usage
)
insert into decisions (lifecycle_id, stan, spender_id, approved, reason, rule_results)
select @lifecycle_id::text, @stan::text, @spender_id::uuid, fits,
       case when fits then @approved_reason::text else @declined_reason::text end,
       case when fits then @approved_rules::jsonb else @declined_rules::jsonb end
  from (select exists (select 1 from usage) as fits) f
returning id, approved;

-- name: CountStuckReservations :one
select count(*) from reservations where status = 'reserved' and created_at < @older_than::timestamptz;
