-- name: CreateAccount :one
-- A repeated code inserts nothing and returns no row; the caller then reads the existing account.
insert into accounts (code, kind) values (@code, @kind)
on conflict (code) do nothing
returning id, code, kind, currency;

-- name: CreateBalance :exec
insert into balances (account_id) values (@account_id);

-- name: GetAccountByCode :one
select id, code, kind, currency from accounts where code = @code;

-- name: GetAccountsByCodes :many
select id, code, kind, currency from accounts where code = any(@codes::text[]);

-- name: GetAccountByID :one
select id, code, kind, currency from accounts where id = @id;
