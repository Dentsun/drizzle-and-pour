-- name: CreateAccount :one
insert into accounts (code, kind) values (@code, @kind)
returning id, code, kind, currency;

-- name: CreateBalance :exec
insert into balances (account_id) values (@account_id);

-- name: GetAccountsByCodes :many
select id, code, kind, currency from accounts where code = any(@codes::text[]);
