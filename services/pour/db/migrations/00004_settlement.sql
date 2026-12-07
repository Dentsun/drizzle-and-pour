-- +goose Up
-- The close goes on past the net: it checks the network's advice, pays the net once and posts it. block_reason says why
-- a blocked batch waits; transfer_intent_key and tx_hash, once set, are never cleared (INV-7).
alter table settlement_batches drop constraint settlement_batches_status_check;
alter table settlement_batches add constraint settlement_batches_status_check
  check (status in ('running', 'blocked', 'computed', 'settling', 'settled', 'receivable'));
alter table settlement_batches
  add column advice_net_minor    bigint not null default 0,
  add column block_reason        text check (block_reason in ('bad_file', 'unknown_card', 'advice_mismatch', 'liquidity_shortfall', 'transfer_failed')),
  add column transfer_intent_key text,
  add column tx_hash             text;
grant update (advice_net_minor, block_reason, transfer_intent_key, tx_hash) on settlement_batches to pour_app;

-- +goose Down
revoke update (advice_net_minor, block_reason, transfer_intent_key, tx_hash) on settlement_batches from pour_app;
alter table settlement_batches
  drop column tx_hash,
  drop column transfer_intent_key,
  drop column block_reason,
  drop column advice_net_minor;
alter table settlement_batches drop constraint settlement_batches_status_check;
alter table settlement_batches add constraint settlement_batches_status_check
  check (status in ('running', 'blocked', 'computed'));
