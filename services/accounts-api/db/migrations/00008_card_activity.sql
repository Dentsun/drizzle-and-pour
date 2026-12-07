-- +goose Up
-- Run as the table owner, like 00001. What accounts-api learns from card.authorized events (ADR 0096): a merchant label per
-- authorization lifecycle and a per-day count per sub-account. The inbox is platform/inbox's table (ADR 0044).
-- shortcut: activity and label rows are never pruned; add a retention job when the tables grow.
create table inbox (
  consumer     text        not null,
  event_id     uuid        not null,
  processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);

-- One row per lifecycle: an incremental authorization shares its base authorization's row. A main-account card has no sub-account.
create table transaction_labels (
  lifecycle_id  text primary key,
  merchant_name text not null check (char_length(merchant_name) <= 100),
  subaccount_id uuid references subaccounts(id),
  created_at    timestamptz not null default now()
);

-- Transactions per UTC day; last_used_at is the latest event time seen for that sub-account on that day.
create table subaccount_activity (
  subaccount_id uuid        not null references subaccounts(id),
  day           date        not null,
  transactions  integer     not null check (transactions >= 0),
  last_used_at  timestamptz not null,
  primary key (subaccount_id, day)
);

-- The consumer finds the spender by the event's ledger account.
create index subaccounts_ledger_account_id_idx on subaccounts (ledger_account_id);

grant select, insert on inbox, transaction_labels, subaccount_activity to accounts_app;
grant update (transactions, last_used_at) on subaccount_activity to accounts_app;

-- +goose Down
drop index subaccounts_ledger_account_id_idx;
drop table subaccount_activity;
drop table transaction_labels;
drop table inbox;
