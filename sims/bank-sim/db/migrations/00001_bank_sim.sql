-- +goose Up
-- The bank's own record of Drizzle's one account (ADR 0089). It lives in Postgres so a restart repeats no debit and
-- forgets no webhook. Timestamps come from the service's clock, so there are no defaults.

-- An inbound ACH transfer. The caller's Idempotency-Key makes a repeat one row.
create table transfers (
  id              text primary key check (id ~ '^bt_[0-9a-f]{32}$'),
  idempotency_key text not null unique,
  account_id      uuid not null,
  amount_minor    bigint not null check (amount_minor > 0),
  created_at      timestamptz not null
);

-- A return reverses a whole transfer, at most once: transfer_id is unique.
create table returns (
  return_id    text primary key check (length(return_id) between 1 and 255),
  transfer_id  text not null unique references transfers (id),
  amount_minor bigint not null check (amount_minor > 0),
  created_at   timestamptz not null
);

-- A debit for a Ramp order. Treasury sends the order's key, so one order is debited once.
create table debits (
  id              text primary key check (id ~ '^db_[0-9a-f]{32}$'),
  idempotency_key text not null unique,
  amount_minor    bigint not null check (amount_minor > 0),
  created_at      timestamptz not null
);

-- Every entry as the statement lists it: signed cents (a return and a debit are negative) and the reference the
-- contract names for each kind.
create view statement_entries as
  select id, 'transfer'::text as kind, amount_minor, account_id::text as ref, created_at from transfers
  union all
  select return_id, 'return', -amount_minor, transfer_id, created_at from returns
  union all
  select id, 'debit', -amount_minor, idempotency_key, created_at from debits;

-- One webhook per transfer or return, written in the same transaction as the entry it announces. body is the exact
-- signed payload, so every attempt carries the same bank transfer ID and the same bytes. A delivery stays pending
-- until accounts-api answers 2xx; failed is a permanent 4xx and never retried.
create table webhook_deliveries (
  id              bigint generated always as identity primary key,
  ref             text not null unique,
  body            bytea not null,
  status          text not null check (status in ('pending', 'delivered', 'failed')),
  attempts        integer not null default 0 check (attempts >= 0),
  next_attempt_at timestamptz not null,
  last_error      text,
  created_at      timestamptz not null,
  updated_at      timestamptz not null
);
create index webhook_deliveries_due on webhook_deliveries (next_attempt_at) where status = 'pending';

-- The fault switches: one row, replaced as a whole by PUT /v1/faults.
create table faults (
  only_row          boolean primary key default true check (only_row),
  slow_ms           integer not null default 0 check (slow_ms between 0 and 60000),
  duplicate_webhook boolean not null default false,
  debit_failures    integer not null default 0 check (debit_failures >= 0)
);
insert into faults (only_row) values (true);

grant select, insert on transfers, returns, debits to bank_sim_app;
grant select, insert on webhook_deliveries to bank_sim_app;
grant update (status, attempts, next_attempt_at, last_error, updated_at) on webhook_deliveries to bank_sim_app;
grant select on faults, statement_entries to bank_sim_app;
grant update (slow_ms, duplicate_webhook, debit_failures) on faults to bank_sim_app;

-- +goose Down
drop table faults, webhook_deliveries;
drop view statement_entries;
drop table debits, returns, transfers;
