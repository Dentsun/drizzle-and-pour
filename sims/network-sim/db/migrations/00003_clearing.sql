-- +goose Up
-- Business date, clearing records and the daily clearing file (ADR 0059, ADR 0063). The date is seeded from the service's
-- clock on first use, never by the migration, so a test on a fake clock starts on its own date.

-- One row: the open business date and the next record number in it. Every queued record and the cut update this row, so
-- they run one at a time: a record queued after the cut lands in the next date and numbering never repeats.
create table business_date (
  id        boolean primary key default true check (id),
  open_date date not null,
  next_seq  integer not null default 1 check (next_seq >= 1)
);

-- The date the 0100 was sent on, carried in DE15. It is stored so a retransmission is the same message byte for byte.
-- The default only fills rows that exist already; the service always sends one.
alter table authorizations add column business_date date not null default current_date;
alter table authorizations alter column business_date drop default;

-- One row per record a merchant queued or a force-post made. source is the queueing request's idempotency scope and
-- key: a retry that re-runs the work returns the row it made. A force-post has a lifecycle ID and no authorization.
-- Interchange is not stored: it is computed when the day is cut and lives in the file.
create table clearing_records (
  id            bigint generated always as identity primary key,
  business_date date not null,
  seq           integer not null check (seq >= 1),
  source        text not null unique,
  lifecycle_id  text not null check (lifecycle_id ~ '^[0-9]{15}$'),
  kind          text not null check (kind in ('purchase', 'refund')),
  pan           text not null,
  amount_minor  bigint not null check (amount_minor between 1 and 999999999999),
  currency      text not null check (currency ~ '^[A-Z]{3}$'),
  final         boolean not null,
  mcc           text not null check (mcc ~ '^[0-9]{4}$'),
  merchant      text not null check (length(merchant) between 1 and 40),
  approval_code text,
  created_at    timestamptz not null,
  unique (business_date, seq)
);
create index clearing_records_lifecycle_idx on clearing_records (lifecycle_id);

-- One file per date, cut once. bytes is the file as cut and is never altered: a fault corrupts only the copy it serves.
-- source is the close request's scope and key, so a retry that re-runs the cut returns the file it made.
create table clearing_files (
  business_date     date primary key,
  source            text not null unique,
  bytes             bytea not null,
  sha256            text not null check (sha256 ~ '^[0-9a-f]{64}$'),
  record_count      integer not null check (record_count >= 0),
  purchases_minor   bigint not null,
  refunds_minor     bigint not null,
  interchange_minor bigint not null,
  net_minor         bigint not null,
  created_at        timestamptz not null
);

grant select, insert on business_date to network_sim_app;
grant update (open_date, next_seq) on business_date to network_sim_app;
grant select, insert on clearing_records, clearing_files to network_sim_app;
grant usage on sequence clearing_records_id_seq to network_sim_app;

-- +goose Down
drop table clearing_files, clearing_records, business_date;
alter table authorizations drop column business_date;
