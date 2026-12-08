-- +goose Up
-- One Ramp order per liquidity key: treasury buys exactly the stored shortfall once, with dollars from the bank, through
-- the local mock provider. intent_key ("ramp:liq:<date>") is the order key, the bank debit's Idempotency-Key, the Ramp
-- workflow ID and the provider transfer's transfers.intent_key. amount_minor is fixed at insert and never recomputed.
-- status moves pending -> debited -> sending -> sent -> confirmed; attempts counts provider failures (bank refusals,
-- failed sends and confirms together), and the third marks the order failed. rearms is the highest operator resume
-- count that re-armed it. provider_nonce is the provider transfer's nonce, provider_tx_hash its mined hash.
create table ramp_orders (
  intent_key       text primary key,
  business_date    date not null,
  amount_minor     bigint not null check (amount_minor > 0),
  status           text not null check (status in ('pending', 'debited', 'sending', 'sent', 'confirmed', 'failed')),
  attempts         int not null default 0 check (attempts >= 0),
  rearms           int not null default 0 check (rearms >= 0),
  provider_nonce   bigint check (provider_nonce >= 0),
  provider_tx_hash text,
  created_at       timestamptz not null,
  updated_at       timestamptz not null
);

-- ramp: the mock provider's transfer to treasury, planned and sent through the transfer loop.
alter table transfers drop constraint transfers_kind_check;
alter table transfers add constraint transfers_kind_check check (kind in ('settlement', 'sweep', 'cancel', 'ramp'));

-- ramp: the provider's transfer seen by the scanner. It is never posted (the Ramp workflow posts ramp_in), and it is a
-- pending inflow until its order is confirmed.
alter table deposits drop constraint deposits_kind_check;
alter table deposits add constraint deposits_kind_check check (kind in ('deposit', 'capital', 'suspense_in', 'sweep', 'ramp'));

grant select, insert on ramp_orders to treasury_app;
grant update (status, attempts, rearms, provider_nonce, provider_tx_hash, updated_at) on ramp_orders to treasury_app;

-- +goose Down
drop table ramp_orders;
alter table deposits drop constraint deposits_kind_check;
alter table deposits add constraint deposits_kind_check check (kind in ('deposit', 'capital', 'suspense_in', 'sweep'));
alter table transfers drop constraint transfers_kind_check;
alter table transfers add constraint transfers_kind_check check (kind in ('settlement', 'sweep', 'cancel'));
