-- name: InsertAPIClient :one
insert into api_clients (customer_id, name, secret_hash, scopes) values (@customer_id, @name, @secret_hash, @scopes)
returning *;

-- name: ListAPIClients :many
-- shortcut: no paging; add a cursor when a customer can hold hundreds of clients.
select * from api_clients where customer_id = @customer_id order by id desc;

-- name: RevokeAPIClient :one
-- Revoking a revoked client changes nothing and still returns it. The customer ID comes from the token, so another
-- customer's client is no row, like an unknown one.
update api_clients set status = 'revoked' where id = @id and customer_id = @customer_id
returning *;

-- name: UseAPIClient :one
-- The secret check, the status check and the last-use stamp in one statement. No row back means an unknown client, a
-- wrong secret or a revoked client, which the caller does not tell apart.
update api_clients set last_used_at = @now
 where id = @id and secret_hash = @secret_hash and status = 'active'
returning customer_id, scopes;

-- name: ListAccountIDsForCustomer :many
select id from accounts where customer_id = @customer_id order by id;
