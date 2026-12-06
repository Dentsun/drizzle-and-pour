-- +goose Up
-- A record is pending until PostRecords handles it once: posted when it reached the ledger, unknown_card when policy
-- knows no such card. match_kind is the ledger's for a posted purchase, NULL for a refund and an unknown card.
alter table clearing_records
  add constraint clearing_records_status_check check (status in ('pending', 'posted', 'unknown_card')),
  add constraint clearing_records_match_kind_check check (match_kind in ('matched', 'late', 'force_post'));

grant update (status, match_kind, ledger_tx_id, updated_at) on clearing_records to pour_app;

-- +goose Down
revoke update (status, match_kind, ledger_tx_id, updated_at) on clearing_records from pour_app;
alter table clearing_records
  drop constraint clearing_records_match_kind_check,
  drop constraint clearing_records_status_check;
