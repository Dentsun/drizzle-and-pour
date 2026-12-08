-- name: CountActiveHolds :one
-- Served by holds_active_expires_at_idx, which is partial on status = 'active'.
select count(*)::bigint as n from holds where status = 'active';

-- name: CountOverdrawnCustomerAccounts :one
-- Customer accounts only (a main account or an agent sub-account): clearing and ach_return may overdraw them, a system
-- account below zero is something else. Available funds are posted less held, as the funds check reads them.
select count(*)::bigint as n
  from balances b join accounts a on a.id = b.account_id
 where starts_with(a.code, 'customer:') and b.posted_minor < b.held_minor;
