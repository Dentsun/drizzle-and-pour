-- name: UnbalancedTransactions :many
-- INV-1 read back from the committed rows: fewer than two entries, or debits not equal to credits.
select t.id,
       count(e.id) as entry_count,
       coalesce(sum(e.amount_minor) filter (where e.direction = 'D'), 0)::bigint as debit_minor,
       coalesce(sum(e.amount_minor) filter (where e.direction = 'C'), 0)::bigint as credit_minor
  from transactions t left join entries e on e.transaction_id = t.id
 group by t.id
having count(e.id) < 2
    or coalesce(sum(e.amount_minor) filter (where e.direction = 'D'), 0) <> coalesce(sum(e.amount_minor) filter (where e.direction = 'C'), 0)
 order by t.id;

-- name: ReplayHolds :many
-- A hold's row beside what its hold_events add up to.
select h.id, h.lifecycle_id, h.account_id, h.status, h.held_minor, h.captured_minor,
       coalesce(sum(he.amount_minor) filter (where he.kind in ('place', 'increment')), 0)::bigint as added_minor,
       coalesce(sum(he.amount_minor) filter (where he.kind = 'reverse'), 0)::bigint as reversed_minor,
       coalesce(sum(he.amount_minor) filter (where he.kind = 'capture'), 0)::bigint as captured_event_minor,
       (count(he.id) filter (where he.kind = 'capture'))::bigint as capture_count
  from holds h left join hold_events he on he.hold_id = h.id
 group by h.id
 order by h.id;
