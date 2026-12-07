-- +goose Up
-- The next nonce to give each sending address. It is seeded from the chain's pending nonce on first use and moves only
-- under a row lock, in the same transaction that stores the intent it was given to, so no nonce is skipped or reused.
-- Addresses are stored checksummed (go-ethereum's Hex()). Timestamps come from the service's clock.
create table nonces (
  address    text primary key,
  next_nonce bigint not null check (next_nonce >= 0),
  updated_at timestamptz not null
);

-- One row per intent: the transfer treasury means to make, written before anything is signed. call_to, call_data and
-- gas_limit are the call fixed at plan time, so every attempt signs the same call. tx_hash is the newest attempt's.
create table transfers (
  intent_key    text primary key,
  kind          text not null check (kind in ('settlement', 'sweep', 'cancel')),
  from_address  text not null,
  to_address    text not null,
  amount_base   bigint not null check (amount_base >= 0),
  nonce         bigint not null check (nonce >= 0),
  call_to       text not null,
  call_data     bytea not null,
  gas_limit     bigint not null check (gas_limit > 0),
  status        text not null check (status in ('intent', 'submitted', 'confirmed', 'failed', 'cancelled')),
  tx_hash       text not null default '',
  confirmations int not null default 0,
  block_number  bigint,
  created_at    timestamptz not null,
  updated_at    timestamptz not null
);

-- A cancel reuses the nonce of the intent the signer refused; any other reuse of a nonce is a bug (INV-7).
create unique index transfers_one_per_nonce_idx on transfers (from_address, nonce) where kind <> 'cancel';

-- Every attempt of a transfer. A stuck transfer gets a new attempt on the same nonce with higher fees; the receipt is
-- looked up for every stored hash, so whichever attempt is mined is found. The row and its fees are stored before the
-- signer is asked, so a retried signing sends the signer the same request; raw_tx and tx_hash are filled once it
-- answers, and an attempt without them was never sent. raw_tx is resubmitted as it is after a reorg or a crash, never
-- signed again. submitted_at is the first time this attempt was sent.
create table transfer_attempts (
  intent_key               text not null references transfers (intent_key),
  attempt                  int not null check (attempt >= 1),
  raw_tx                   bytea,
  tx_hash                  text unique,
  max_fee_per_gas          bigint not null check (max_fee_per_gas >= 0),
  max_priority_fee_per_gas bigint not null check (max_priority_fee_per_gas >= 0),
  submitted_at             timestamptz,
  created_at               timestamptz not null,
  primary key (intent_key, attempt)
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

grant select, insert on nonces, transfers, transfer_attempts to treasury_app;
grant update (next_nonce, updated_at) on nonces to treasury_app;
grant update (status, tx_hash, confirmations, block_number, updated_at) on transfers to treasury_app;
grant update (raw_tx, tx_hash, submitted_at) on transfer_attempts to treasury_app;
grant select, insert, delete on outbox to treasury_app;

-- +goose Down
drop table outbox, transfer_attempts, transfers, nonces;
