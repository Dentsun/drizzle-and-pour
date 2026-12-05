-- +goose Up
-- The role is created outside the migration (Compose init script or the test harness), so the
-- migration can run as the table owner while the service connects as ledger_app.
-- +goose StatementBegin
do $$
begin
  if not exists (select from pg_roles where rolname = 'ledger_app') then
    raise exception 'role ledger_app does not exist: create it first (deploy/compose/postgres/init/02-ledger-role.sh)';
  end if;
end $$;
-- +goose StatementEnd

create table accounts (
  id         uuid primary key default uuidv7(),
  code       text not null unique,
  kind       text not null check (kind in ('asset', 'liability', 'revenue', 'expense', 'equity')),
  currency   char(3) not null default 'USD',
  created_at timestamptz not null default now()
);

create table balances (
  account_id   uuid primary key references accounts (id),
  posted_minor bigint not null default 0,
  held_minor   bigint not null default 0 check (held_minor >= 0),
  version      bigint not null default 0
);

create table transactions (
  id              uuid primary key default uuidv7(),
  idempotency_key text not null unique,
  type            text not null,
  business_date   date not null,
  reference       jsonb not null,
  reverses        uuid unique references transactions (id),
  created_at      timestamptz not null default now()
);

create table entries (
  id             uuid primary key default uuidv7(),
  transaction_id uuid not null references transactions (id),
  account_id     uuid not null references accounts (id),
  direction      char(1) not null check (direction in ('D', 'C')),
  amount_minor   bigint not null check (amount_minor > 0)
);

create table holds (
  id               uuid primary key default uuidv7(),
  account_id       uuid not null references accounts (id),
  lifecycle_id     text not null unique,
  authorized_minor bigint not null,
  captured_minor   bigint not null default 0,
  held_minor       bigint not null check (held_minor >= 0),
  status           text not null check (status in ('active', 'captured', 'reversed', 'expired')),
  expires_at       timestamptz not null,
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now()
);

create table hold_events (
  id              uuid primary key default uuidv7(),
  hold_id         uuid not null references holds (id),
  idempotency_key text not null unique,
  kind            text not null check (kind in ('place', 'increment', 'reverse', 'capture', 'expire', 'tombstone')),
  amount_minor    bigint not null,
  created_at      timestamptz not null default now()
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

create index entries_account_id_id_idx on entries (account_id, id);
create index entries_transaction_id_idx on entries (transaction_id);
create index transactions_business_date_idx on transactions (business_date);
create index transactions_created_at_idx on transactions (created_at);
create index holds_active_expires_at_idx on holds (expires_at) where status = 'active';

-- INV-1: checked at commit, from both tables, so a transaction with no entries is caught too.
-- The pinned search_path and public. names stop a session shadowing entries with a temp table.
-- +goose StatementBegin
create function assert_balanced(t uuid) returns void language plpgsql
  set search_path = public, pg_temp as $$
declare r record;
begin
  select count(*) n,
         coalesce(sum(amount_minor) filter (where direction = 'D'), 0) d,
         coalesce(sum(amount_minor) filter (where direction = 'C'), 0) c
    into r from public.entries where transaction_id = t;
  if r.n < 2 or r.d <> r.c then
    raise exception 'transaction % is unbalanced', t using errcode = 'check_violation';
  end if;
end $$;
-- +goose StatementEnd

-- tg_argv[0] names the column that holds the transaction ID on the firing table.
-- +goose StatementBegin
create function assert_balanced_trigger() returns trigger language plpgsql
  set search_path = public, pg_temp as $$
begin
  perform public.assert_balanced((to_jsonb(new) ->> tg_argv[0])::uuid);
  return null;
end $$;
-- +goose StatementEnd

create constraint trigger entries_balanced after insert on entries
  deferrable initially deferred for each row execute function assert_balanced_trigger('transaction_id');
create constraint trigger transactions_balanced after insert on transactions
  deferrable initially deferred for each row execute function assert_balanced_trigger('id');

-- System chart with fixed IDs (INV-3 keeps accounts insert-only at runtime, so these never change).
insert into accounts (id, code, kind) values
  ('00000000-0000-7000-8000-000000000001', 'treasury_usdc', 'asset'),
  ('00000000-0000-7000-8000-000000000002', 'deposit_usdc', 'asset'),
  ('00000000-0000-7000-8000-000000000003', 'bank_cash', 'asset'),
  ('00000000-0000-7000-8000-000000000004', 'ramp_in_transit', 'asset'),
  ('00000000-0000-7000-8000-000000000005', 'network_payable', 'liability'),
  ('00000000-0000-7000-8000-000000000006', 'suspense', 'liability'),
  ('00000000-0000-7000-8000-000000000007', 'interchange_revenue', 'revenue'),
  ('00000000-0000-7000-8000-000000000008', 'equity_capital', 'equity');
insert into balances (account_id) select id from accounts;

-- INV-3: no UPDATE or DELETE on the fact tables.
revoke all on all tables in schema public from ledger_app;
grant select, insert on accounts, transactions, entries, hold_events to ledger_app;
grant select, insert, update on balances, holds to ledger_app;
grant select, insert, delete on outbox to ledger_app;

-- +goose Down
drop table outbox, hold_events, holds, entries, transactions, balances, accounts;
drop function assert_balanced_trigger();
drop function assert_balanced(uuid);
