-- +goose Up
-- Run as the table owner. The service's daily prune deletes inbox rows older than its retention (ADR 0114).
grant delete on inbox to recon_app;

-- +goose Down
revoke delete on inbox from recon_app;
