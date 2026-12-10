-- +goose Up
-- The acquirer's payout to each merchant (ADR 0127): one row per merchant and settled business date, the key
-- payout:<merchant>:<date>. A row that sends is stored with its signed transfer before anything is broadcast, so a
-- restart rebroadcasts the same bytes and the key is never signed twice (INV-7).
create table payouts (
  merchant_id       text not null references merchants (merchant_id),
  business_date     date not null references clearing_files (business_date),
  currency          text not null check (currency ~ '^[A-Z]{3}$'),
  captures_minor    bigint not null check (captures_minor >= 0),
  refunds_minor     bigint not null check (refunds_minor >= 0),
  interchange_minor bigint not null,
  fee_minor         bigint not null check (fee_minor = captures_minor / 200),
  payout_minor      bigint not null check (payout_minor = captures_minor - refunds_minor - interchange_minor - fee_minor),
  status            text not null check (status in ('pending', 'sent', 'confirmed', 'reverted', 'no_address', 'nothing_due')),
  payout_address    text check (payout_address ~ '^0x[0-9a-fA-F]{40}$'),
  nonce             bigint check (nonce >= 0),
  tx_hash           text check (tx_hash ~ '^0x[0-9a-f]{64}$'),
  raw_tx            bytea,
  block_number      bigint check (block_number >= 0),
  created_at        timestamptz not null,
  updated_at        timestamptz not null,
  primary key (merchant_id, business_date),
  -- A transfer row holds everything a rebroadcast needs; a row that sends nothing holds none of it.
  check (num_nonnulls(payout_address, nonce, tx_hash, raw_tx) =
         case when status in ('pending', 'sent', 'confirmed', 'reverted') then 4 else 0 end),
  check ((block_number is not null) = (status in ('confirmed', 'reverted')))
);
create unique index payouts_nonce_idx on payouts (nonce) where nonce is not null;
create unique index payouts_tx_hash_idx on payouts (tx_hash) where tx_hash is not null;

grant select, insert on payouts to network_sim_app;
grant update (status, block_number, updated_at) on payouts to network_sim_app;

-- +goose Down
drop table payouts;
