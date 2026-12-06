-- +goose Up
-- ComputeNet fills the day's totals and moves the batch to computed.
grant update (purchases_minor, refunds_minor, interchange_minor, net_minor) on settlement_batches to pour_app;

-- +goose Down
revoke update (purchases_minor, refunds_minor, interchange_minor, net_minor) on settlement_batches from pour_app;
