-- +goose Up
-- transfer_cancelled: the day's settlement transfer was cancelled (refused, or cancelled by an operator), and the day
-- waits for an operator's retry. transfer_failed now means the transfer reverted.
alter table settlement_batches drop constraint settlement_batches_block_reason_check;
alter table settlement_batches add constraint settlement_batches_block_reason_check
  check (block_reason in ('bad_file', 'unknown_card', 'advice_mismatch', 'liquidity_shortfall', 'transfer_failed', 'transfer_unverified',
                          'transfer_cancelled'));

-- +goose Down
alter table settlement_batches drop constraint settlement_batches_block_reason_check;
alter table settlement_batches add constraint settlement_batches_block_reason_check
  check (block_reason in ('bad_file', 'unknown_card', 'advice_mismatch', 'liquidity_shortfall', 'transfer_failed', 'transfer_unverified'));
