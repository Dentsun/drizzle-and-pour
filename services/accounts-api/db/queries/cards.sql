-- name: InsertCard :one
-- No row back means the number collided with another card's: the caller draws a new one.
insert into cards (account_id, subaccount_id, pan_hmac, last4, expiry)
values (@account_id, @subaccount_id, @pan_hmac, @last4, @expiry)
on conflict (pan_hmac) do nothing
returning *;

-- name: GetCardForCustomer :one
-- A customer's own card: a sub-account's card is no row here, its rules live on the sub-account. The customer ID comes from the
-- token, so a foreign card is no row, like an unknown one.
select c.*
  from cards c join accounts a on a.id = c.account_id
 where c.id = @id and a.customer_id = @customer_id and c.subaccount_id is null;

-- name: LockCardForCustomer :one
select c.*
  from cards c join accounts a on a.id = c.account_id
 where c.id = @id and a.customer_id = @customer_id and c.subaccount_id is null
   for update of c;

-- name: UpdateCard :one
update cards
   set status = @status, per_txn_limit_minor = @per_txn_limit_minor, daily_limit_minor = @daily_limit_minor,
       blocked_mccs = @blocked_mccs, updated_at = now()
 where id = @id
returning *;

-- name: GetOpenCardOfSubaccount :one
select * from cards where subaccount_id = @subaccount_id and status <> 'closed';

-- name: CloseCardOfSubaccount :exec
update cards set status = 'closed', updated_at = now() where subaccount_id = @subaccount_id and status <> 'closed';
