-- +goose Up
-- Run as the table owner, like 00001 (ADR 0051).

-- An integrator's credential for one customer. The secret is shown once and only its SHA-256 is kept: it is 32 random
-- bytes, so a slow hash would buy nothing and would cost every token request.
create table api_clients (
  id           uuid primary key default uuidv7(),
  customer_id  uuid not null references customers(id),
  name         text not null,
  secret_hash  bytea not null check (octet_length(secret_hash) = 32),
  scopes       text[] not null check (cardinality(scopes) >= 1),
  status       text not null default 'active' check (status in ('active', 'revoked')),
  last_used_at timestamptz,
  created_at   timestamptz not null default now()
);
create index api_clients_customer_id_idx on api_clients (customer_id, id);

-- Who created the agent, so everything a client creates records the client.
alter table agents add column created_by_client_id uuid references api_clients(id);

grant select, insert on api_clients to accounts_app;
grant update (status, last_used_at) on api_clients to accounts_app;

-- +goose Down
alter table agents drop column created_by_client_id;
drop table api_clients;
