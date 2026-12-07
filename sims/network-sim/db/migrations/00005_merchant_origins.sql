-- +goose Up
-- The browser tokenizer (ADR 0087): the exact origins whose pages may call the payment-token route for each merchant.
-- Start-up sets them from DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS; empty means no browser may call for that merchant.
alter table merchants add column allowed_origins text[] not null default '{}';

grant update (allowed_origins) on merchants to network_sim_app;

-- +goose Down
revoke update (allowed_origins) on merchants from network_sim_app;
alter table merchants drop column allowed_origins;
