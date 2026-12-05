-- +goose Up
create index entries_account_id_transaction_id_idx on entries (account_id, transaction_id);
create index holds_account_id_id_idx on holds (account_id, id);

-- +goose Down
drop index holds_account_id_id_idx;
drop index entries_account_id_transaction_id_idx;
