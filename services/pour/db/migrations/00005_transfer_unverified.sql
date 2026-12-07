-- +goose Up
-- transfer_unverified: the day's settlement transfer ended unverified, and the day waits for an operator.
alter table settlement_batches drop constraint settlement_batches_block_reason_check;
alter table settlement_batches add constraint settlement_batches_block_reason_check
  check (block_reason in ('bad_file', 'unknown_card', 'advice_mismatch', 'liquidity_shortfall', 'transfer_failed', 'transfer_unverified'));

-- +goose Down
alter table settlement_batches drop constraint settlement_batches_block_reason_check;
alter table settlement_batches add constraint settlement_batches_block_reason_check
  check (block_reason in ('bad_file', 'unknown_card', 'advice_mismatch', 'liquidity_shortfall', 'transfer_failed'));
