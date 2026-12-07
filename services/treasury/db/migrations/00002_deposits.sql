-- +goose Up
-- One deposit address per customer account. The key lives in the signer under key_label ("dep:<account_id>");
-- ledger_account_code ("customer:<account_id>") is the account deposits are credited to, since postings name accounts
-- by code. address is checksummed (go-ethereum's Hex()).
create table deposit_addresses (
  account_id          text primary key,
  ledger_account_code text not null,
  address             text not null unique,
  key_label           text not null unique,
  created_at          timestamptz not null
);

-- One row per token Transfer log the scanner saw, to a deposit address or to treasury; the log's (tx_hash, log_index)
-- makes a rescan or an overlapping poll a no-op. kind is how the log is posted: deposit (to a deposit address), capital
-- or suspense_in (to treasury from a capital source or from anyone else), or sweep (to treasury from a deposit address:
-- the sweep's own leg, recorded and never posted). credited_minor is the whole cents posted and dust_base the sub-cent
-- remainder, which stays on the row; a deposit under one cent ends as dust, never posted. block_time is the block's
-- timestamp, read when the row is confirmed; every posting for the row takes its UTC date as the business date.
create table deposits (
  tx_hash        text not null,
  log_index      int not null check (log_index >= 0),
  address        text not null,
  sender         text not null,
  kind           text not null check (kind in ('deposit', 'capital', 'suspense_in', 'sweep')),
  amount_base    bigint not null check (amount_base >= 0),
  credited_minor bigint not null check (credited_minor >= 0),
  dust_base      bigint not null check (dust_base >= 0),
  block_number   bigint not null check (block_number >= 0),
  block_hash     text not null,
  block_time     timestamptz,
  status         text not null check (status in ('detected', 'confirmed', 'credited', 'swept', 'orphaned', 'dust')),
  created_at     timestamptz not null,
  updated_at     timestamptz not null,
  primary key (tx_hash, log_index)
);

create index deposits_status_idx on deposits (status);

-- The scanner's position per chain: the last block scanned and its hash. A hash that is no longer canonical means a
-- reorg, and the scanner steps back.
create table chain_cursor (
  chain_id   bigint primary key,
  last_block bigint not null check (last_block >= 0),
  last_hash  text not null,
  updated_at timestamptz not null
);

grant select, insert on deposit_addresses, deposits, chain_cursor to treasury_app;
grant update (block_number, block_hash, block_time, status, updated_at) on deposits to treasury_app;
grant update (last_block, last_hash, updated_at) on chain_cursor to treasury_app;

-- +goose Down
drop table chain_cursor, deposits, deposit_addresses;
