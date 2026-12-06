-- +goose Up
-- The acquirer API (ADR 0050): merchant API keys, one-time payment tokens, and the expiry of a stored reply that holds a token.

-- A merchant API key is high-entropy and random, so a plain SHA-256 is enough; the key itself is never stored.
alter table merchants add column api_key_hash bytea check (octet_length(api_key_hash) = 32);
create unique index merchants_api_key_hash_idx on merchants (api_key_hash) where api_key_hash is not null;

-- The outside merchant of Shop3 (its default SHOP3_MERCHANT_ID). The name and category are what DE43 and DE18 carry.
insert into merchants (merchant_id, name, mcc) values ('SHOP30000000001', 'SHOP3 ONLINE', '5651');

-- One row per token. The token itself is kept nowhere here; the card number stays so the 0100 can be built (ADR 0033).
create table payment_tokens (
  token_hash          bytea primary key check (octet_length(token_hash) = 32),
  pan                 text not null,
  expiry              text not null check (expiry ~ '^[0-9]{4}$'),
  merchant_id         text not null references merchants (merchant_id),
  checkout_session_id text not null,
  max_amount_minor    bigint not null check (max_amount_minor between 1 and 999999999999),
  currency            text not null check (currency ~ '^[A-Z]{3}$'),
  expires_at          timestamptz not null,
  used_at             timestamptz,
  created_at          timestamptz not null
);

-- A stored token reply holds the token, so it goes when the token expires. Null for every other reply.
alter table idempotency_replies add column expires_at timestamptz;
create index idempotency_replies_expires_at_idx on idempotency_replies (expires_at) where expires_at is not null;

grant update (api_key_hash) on merchants to network_sim_app;
grant select, insert on payment_tokens to network_sim_app;
grant update (used_at) on payment_tokens to network_sim_app;
-- A retry that takes over an abandoned claim takes over its request too.
grant update (fingerprint, expires_at) on idempotency_replies to network_sim_app;

-- +goose Down
alter table idempotency_replies drop column expires_at;
drop table payment_tokens;
delete from merchants where merchant_id = 'SHOP30000000001';
alter table merchants drop column api_key_hash;
