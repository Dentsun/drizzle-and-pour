-- +goose Up
-- Run as the table owner, like 00001. One row per bank message, keyed by the bank's ID (a deposit's bank_transfer_id or
-- a return's return_id). It is written as planned before the ledger posting and marked applied in the transaction that
-- writes the bank_transfer.applied event, so the intent is recorded before the effect (ADR 0089).
create table bank_transfers (
  bank_transfer_id text primary key check (bank_transfer_id ~ '^[!-~]{1,255}$'),
  kind             text not null check (kind in ('deposit', 'return')),
  account_id       uuid not null references accounts(id),
  amount_minor     bigint not null check (amount_minor > 0),
  -- A deposit is returned at most once.
  return_of        text unique references bank_transfers(bank_transfer_id),
  status           text not null default 'planned' check (status in ('planned', 'applied')),
  created_at       timestamptz not null default now(),
  check ((kind = 'return') = (return_of is not null))
);

grant select, insert on bank_transfers to accounts_app;
grant update (status) on bank_transfers to accounts_app;

-- +goose Down
drop table bank_transfers;
