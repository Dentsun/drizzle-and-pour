-- +goose Up
-- SummarizeCustomer finds a customer's sub-accounts by code prefix as a byte range. The unique index on code sorts by
-- the database collation, in which a range is not a prefix; this one sorts by bytes.
create index accounts_code_bytes_idx on accounts ((code collate "C"));

-- +goose Down
drop index accounts_code_bytes_idx;
