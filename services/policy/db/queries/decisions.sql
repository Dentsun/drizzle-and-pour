-- name: LockDecisionKey :exec
-- The idempotency claim for (lifecycle, stan): a concurrent duplicate waits here until the first transaction ends.
select pg_advisory_xact_lock(hashtextextended(@lifecycle_id::text || ':' || @stan::text, 0));

-- name: GetDecisionByKey :one
select d.id, d.lifecycle_id, d.stan, d.approved, d.reason, d.rule_results, d.created_at, s.account_id, s.ledger_account_id
  from decisions d left join spenders s on s.id = d.spender_id
 where d.lifecycle_id = @lifecycle_id and d.stan = @stan;

-- name: GetDecision :one
select d.id, d.lifecycle_id, d.stan, d.approved, d.reason, d.rule_results, d.created_at, s.account_id, s.ledger_account_id
  from decisions d left join spenders s on s.id = d.spender_id
 where d.id = @id;

-- name: InsertDecision :one
insert into decisions (lifecycle_id, stan, spender_id, approved, reason, rule_results)
values (@lifecycle_id, @stan, @spender_id, @approved, @reason, @rule_results)
returning id, created_at;
