-- +goose Up
-- One row per run. The idempotency key returns the stored run; id orders runs, so "the previous run" is the row with
-- the next lower id (runs are serialized by an advisory lock). Timestamps come from the service's clock.
create table recon_runs (
  id                bigint generated always as identity primary key,
  business_date     date not null,
  run_no            integer not null,
  idempotency_key   text not null unique,
  block_number      bigint not null,
  exceptions_opened integer not null,
  created_at        timestamptz not null,
  unique (business_date, run_no)
);

-- The in-flight items a run listed at its block: explained differences, not breaks.
create table pending_items (
  run_id      bigint not null references recon_runs (id),
  kind        text not null,
  ref         text not null,
  amount_base bigint not null,
  primary key (run_id, kind, ref)
);

-- At most one exception per (date, type, ref), so a rerun or a redelivered event opens nothing twice and a resolved
-- exception never reopens. ref is '' for one about the whole day.
create table exceptions (
  id            uuid primary key default uuidv7(),
  business_date date not null,
  type          text not null,
  ref           text not null default '',
  detail        text not null,
  status        text not null check (status in ('open', 'resolved')),
  note          text,
  resolve_key   text,
  opened_at     timestamptz not null,
  resolved_at   timestamptz,
  unique (business_date, type, ref)
);

create table inbox (
  consumer     text        not null,
  event_id     uuid        not null,
  processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);

create table outbox (
  id             uuid primary key default uuidv7(),
  aggregate_type text not null,
  aggregate_id   text not null,
  event_type     text not null,
  payload        bytea not null,
  traceparent    text,
  created_at     timestamptz not null default now()
);

grant select, insert on recon_runs, pending_items, exceptions, inbox to recon_app;
grant update (status, note, resolve_key, resolved_at) on exceptions to recon_app;
grant select, insert, delete on outbox to recon_app;

-- +goose Down
drop table outbox, inbox, exceptions, pending_items, recon_runs;
