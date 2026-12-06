-- +goose Up
-- One row per distinct file received for a date. sha256 is the hex hash of the whole body as served, so a corrected
-- file for a rejected day is a new row. body_sha256 is the hash of every line before the trailer, compared with the
-- trailer's own. bytes is the stored copy with every card number replaced by its HMAC; the raw body is never stored.
-- Both are NULL for a file that could not be parsed. Timestamps come from the service's clock, so there are no defaults.
create table clearing_files (
  id            uuid primary key default uuidv7(),
  business_date date not null,
  sha256        text not null,
  body_sha256   text,
  bytes         bytea,
  status        text not null check (status in ('received', 'validated', 'rejected', 'processed')),
  created_at    timestamptz not null,
  updated_at    timestamptz not null,
  unique (business_date, sha256)
);

-- At most one accepted file per date, so no date posts twice (INV-6).
create unique index clearing_files_one_accepted_idx on clearing_files (business_date)
  where status in ('validated', 'processed');

create table clearing_records (
  id                uuid primary key default uuidv7(),
  file_id           uuid not null references clearing_files (id),
  seq               integer not null,
  lifecycle_id      text not null,
  kind              text not null check (kind in ('purchase', 'refund')),
  pan_hmac          bytea not null,
  amount_minor      bigint not null check (amount_minor > 0),
  currency          text not null,
  interchange_minor bigint not null check (interchange_minor >= 0 and interchange_minor <= amount_minor),
  final             boolean not null,
  mcc               text not null,
  merchant          text not null,
  approval_code     text,
  status            text not null,
  match_kind        text,
  ledger_tx_id      text,
  created_at        timestamptz not null,
  updated_at        timestamptz not null,
  unique (file_id, seq)
);

-- One row per business date. run_id is the Temporal run that last wrote the row: a close resets a blocked batch only
-- when Temporal started a new run.
create table settlement_batches (
  business_date     date primary key,
  status            text not null check (status in ('running', 'blocked', 'computed')),
  file_id           uuid references clearing_files (id),
  record_count      integer not null default 0,
  run_id            text not null,
  purchases_minor   bigint not null default 0,
  refunds_minor     bigint not null default 0,
  interchange_minor bigint not null default 0,
  net_minor         bigint not null default 0,
  created_at        timestamptz not null,
  updated_at        timestamptz not null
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

grant select, insert on clearing_files, clearing_records, settlement_batches to pour_app;
grant update (status, updated_at) on clearing_files to pour_app;
grant update (status, file_id, record_count, run_id, updated_at) on settlement_batches to pour_app;
grant select, insert, delete on outbox to pour_app;

-- +goose Down
drop table outbox, settlement_batches, clearing_records, clearing_files;
