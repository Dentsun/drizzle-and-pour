-- +goose Up
-- Run as the table owner, like 00001.

-- A key is unique within a scope: 'signup' for the public sign-up, the customer and route for everything else (ADR 0042).
-- A scope column rather than a prefixed key, so no sign-up key can be made to equal another customer's scoped key.
alter table idempotency_keys add column scope text not null default 'signup';
alter table idempotency_keys alter column scope drop default;
alter table idempotency_keys drop constraint idempotency_keys_pkey;
alter table idempotency_keys add primary key (scope, key);

create table agents (
  id                        uuid primary key default uuidv7(),
  account_id                uuid not null references accounts(id),
  name                      text not null,
  external_ref              text not null,
  ledger_account_id         uuid,
  status                    text not null default 'pending' check (status in ('pending', 'active', 'frozen', 'closing', 'closed')),
  per_txn_limit_minor       bigint not null check (per_txn_limit_minor between 1 and 999999999999),
  daily_limit_minor         bigint not null check (daily_limit_minor between 1 and 999999999999),
  blocked_mccs              text[] not null default '{}',
  allowed_merchants         text[] not null default '{}',
  expires_at                timestamptz,
  version                   bigint not null default 1,
  -- SHA-256 of the normalized create request: the same external_ref with another body is a conflict (ADR 0043).
  create_fingerprint        bytea not null,
  opening_allocation_minor  bigint not null default 0 check (opening_allocation_minor between 0 and 999999999999),
  opening_allocation_status text not null default 'none' check (opening_allocation_status in ('none', 'allocated', 'refused')),
  created_at                timestamptz not null default now(),
  updated_at                timestamptz not null default now(),
  unique (account_id, external_ref)
);
create index agents_closing_idx on agents (id) where status = 'closing';

create table cards (
  id                  uuid primary key default uuidv7(),
  account_id          uuid not null references accounts(id),
  agent_id            uuid references agents(id),
  pan_hmac            bytea not null unique check (octet_length(pan_hmac) = 32),
  last4               text not null check (last4 ~ '^[0-9]{4}$'),
  expiry              text not null check (expiry ~ '^[0-9]{4}$'),
  status              text not null default 'active' check (status in ('active', 'frozen', 'closed')),
  per_txn_limit_minor bigint not null default 50000 check (per_txn_limit_minor between 1 and 999999999999),
  daily_limit_minor   bigint not null default 200000 check (daily_limit_minor between 1 and 999999999999),
  blocked_mccs        text[] not null default '{}',
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now()
);
-- An agent has one card that is not closed.
create unique index cards_one_open_card_per_agent on cards (agent_id) where agent_id is not null and status <> 'closed';
create index cards_account_id_idx on cards (account_id);

create table outbox (
  id             uuid primary key default uuidv7(),
  aggregate_type text not null,
  aggregate_id   text not null,
  event_type     text not null,
  payload        bytea not null,
  traceparent    text,
  created_at     timestamptz not null default now()
);

grant select, insert on agents, cards to accounts_app;
grant update (ledger_account_id, status, per_txn_limit_minor, daily_limit_minor, blocked_mccs, allowed_merchants, expires_at,
              version, opening_allocation_status, updated_at) on agents to accounts_app;
grant update (status, per_txn_limit_minor, daily_limit_minor, blocked_mccs, updated_at) on cards to accounts_app;
grant select, insert, delete on outbox to accounts_app;

-- +goose Down
drop table outbox, cards, agents;
alter table idempotency_keys drop constraint idempotency_keys_pkey;
alter table idempotency_keys drop column scope;
alter table idempotency_keys add primary key (key);
