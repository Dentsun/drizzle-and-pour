-- name: CreateCustomer :one
-- No row back means the email is taken.
insert into customers (email, password_hash, display_name) values (@email, @password_hash, sqlc.narg('display_name'))
on conflict (email) do nothing
returning id;

-- name: GetCustomerByEmail :one
select id, password_hash from customers where email = @email;

-- name: GetCustomerProfile :one
select email, display_name from customers where id = @id;

-- name: CreateAccount :exec
insert into accounts (id, customer_id, ledger_account_id) values (@id, @customer_id, @ledger_account_id);

-- name: GetAccountForCustomer :one
-- The customer ID comes from the token, never from the URL: a foreign account is no row, like an unknown one.
select id, customer_id, ledger_account_id, funding_source, mode, status
  from accounts where id = @id and customer_id = @customer_id;

-- name: SetAccountMode :one
-- Scoped by the token's customer like GetAccountForCustomer: a foreign account is no row, and nothing changes.
update accounts set mode = @mode
 where id = @id and customer_id = @customer_id
returning id, customer_id, ledger_account_id, funding_source, mode, status;
