-- +goose Up
-- One row per message, keyed by its dedupe key (auth|DE32|DE11|DE7 or rev|DE32|DE11|DE7). The row is the claim, the
-- state machine and the stored reply: a repeat of the message is answered from it. Timestamps come from the service's
-- clock, so there are no defaults.
create table auth_messages (
  dedupe_key        text primary key,
  kind              text not null check (kind in ('auth', 'increment', 'reversal')),
  lifecycle_id      text not null,
  stan              text not null,
  -- The request amount. A reversal has none, so it holds what the reversal released once it is done.
  amount_minor      bigint not null check (amount_minor >= 0),
  new_total_minor   bigint,
  account_id        text,
  ledger_account_id text,
  response_code     text,
  approval_code     text,
  hold_id           text,
  status            text not null check (status in ('in_flight', 'done', 'void_pending', 'voided')),
  created_at        timestamptz not null,
  updated_at        timestamptz not null
);

create index auth_messages_lifecycle_idx on auth_messages (lifecycle_id);
create index auth_messages_void_pending_idx on auth_messages (updated_at) where status = 'void_pending';

create table outbox (
  id             uuid primary key default uuidv7(),
  aggregate_type text not null,
  aggregate_id   text not null,
  event_type     text not null,
  payload        bytea not null,
  traceparent    text,
  created_at     timestamptz not null default now()
);

-- The service never rewrites a stored decision: it moves a row out of in_flight once and records the outcome.
grant select, insert on auth_messages to card_auth_app;
grant update (status, response_code, approval_code, hold_id, account_id, ledger_account_id, amount_minor, created_at, updated_at)
  on auth_messages to card_auth_app;
grant select, insert, delete on outbox to card_auth_app;

-- +goose Down
drop table outbox, auth_messages;
