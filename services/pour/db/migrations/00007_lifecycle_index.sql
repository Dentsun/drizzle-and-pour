-- +goose Up
-- The ops timeline reads a payment's clearing records by lifecycle across every date.
create index clearing_records_lifecycle_idx on clearing_records (lifecycle_id);

-- +goose Down
drop index clearing_records_lifecycle_idx;
