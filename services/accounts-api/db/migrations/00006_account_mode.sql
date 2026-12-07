-- +goose Up
-- Run as the table owner, like 00001. The customer sets the account mode (ADR 0090); nothing else on the row changes.
grant update (mode) on accounts to accounts_app;

-- +goose Down
revoke update (mode) on accounts from accounts_app;
