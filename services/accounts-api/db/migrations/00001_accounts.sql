-- +goose Up
-- Run as the table owner. The accounts_app role is created by deploy/compose/postgres/init/03-accounts-role.sh (and by
-- the test harness) and gets only what the service needs.
create table customers (
  id            uuid primary key default uuidv7(),
  email         text not null unique check (email = lower(email)),
  password_hash text not null,
  created_at    timestamptz not null default now()
);

create table accounts (
  id                uuid primary key default uuidv7(),
  customer_id       uuid not null references customers(id),
  ledger_account_id uuid not null,
  funding_source    text not null default 'custodial' check (funding_source = 'custodial'),
  mode              text not null default 'usd' check (mode in ('usd', 'usdc_visible')),
  status            text not null default 'active' check (status in ('active', 'frozen', 'closed')),
  created_at        timestamptz not null default now()
);
create index accounts_customer_id_idx on accounts (customer_id);

-- shortcut: keys are never deleted; add a sweep before real traffic (ADR 0040).
-- A request claims its key and stores its reply in one transaction, so a row is always complete once visible.
create table idempotency_keys (
  key         text primary key,
  fingerprint bytea not null,
  status_code smallint,
  reply       bytea,
  created_at  timestamptz not null default now()
);

revoke all on all tables in schema public from accounts_app;
grant select, insert on customers, accounts to accounts_app;
grant select, insert on idempotency_keys to accounts_app;
grant update (status_code, reply) on idempotency_keys to accounts_app;

-- +goose Down
drop table idempotency_keys, accounts, customers;
