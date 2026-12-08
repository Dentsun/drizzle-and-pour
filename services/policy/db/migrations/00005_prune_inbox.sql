-- +goose Up
-- Run as the table owner. The service's daily prune deletes inbox rows older than its retention (ADR 0114).
grant delete on inbox to policy_app;
comment on table inbox is 'One row per event a consumer has applied, kept for the inbox retention and then pruned (ADR 0114).';

-- +goose Down
revoke delete on inbox from policy_app;
comment on table inbox is 'One row per event a consumer has applied. Rows are never pruned yet; the daily prune job is not built (ADR 0044).';
