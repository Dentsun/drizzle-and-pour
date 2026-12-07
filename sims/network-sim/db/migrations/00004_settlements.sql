-- +goose Up
-- What the network's settlement wallet received (ADR 0069): one row per confirmed USDC Transfer log to it. The network
-- checks its own wallet; Drizzle saying it paid is not proof.

-- A log is stored once. business_date is the closed day it paid, set when its amount equals that day's net in base units;
-- a day is paid by at most one log. A log that matches no day stays null.
create table settlements (
  id            bigint generated always as identity primary key,
  tx_hash       text not null check (tx_hash ~ '^0x[0-9a-f]{64}$'),
  log_index     integer not null check (log_index >= 0),
  block_number  bigint not null check (block_number >= 0),
  amount_base   bigint not null check (amount_base >= 0),
  business_date date references clearing_files (business_date),
  created_at    timestamptz not null,
  unique (tx_hash, log_index)
);
create unique index settlements_business_date_idx on settlements (business_date) where business_date is not null;

-- One row: the first block the watcher has not scanned. The row lock serializes pollers.
create table settlement_scan (
  id         boolean primary key default true check (id),
  next_block bigint not null check (next_block >= 0)
);
insert into settlement_scan (next_block) values (0);

grant select, insert on settlements to network_sim_app;
grant update (business_date) on settlements to network_sim_app;
grant usage on sequence settlements_id_seq to network_sim_app;
grant select on settlement_scan to network_sim_app;
grant update (next_block) on settlement_scan to network_sim_app;

-- +goose Down
drop table settlement_scan, settlements;
