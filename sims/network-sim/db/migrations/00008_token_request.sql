-- +goose Up
-- A token authorization keeps the 0100 it sent and the acquirer call that spent the token (ADR 0118), stored in the
-- spend's transaction. A retry of that same call after a crash resends these bytes instead of refusing the spent token.
-- All three are null for an authorization the control API made.
alter table authorizations
  add column request    bytea,
  add column token_hash bytea check (octet_length(token_hash) = 32),
  add column call_hash  bytea check (octet_length(call_hash) = 32);
-- A token is spent once, so it names at most one authorization.
create unique index authorizations_token_hash_idx on authorizations (token_hash) where token_hash is not null;
grant update (request, token_hash, call_hash) on authorizations to network_sim_app;

-- +goose Down
revoke update (request, token_hash, call_hash) on authorizations from network_sim_app;
alter table authorizations drop column call_hash, drop column token_hash, drop column request;
