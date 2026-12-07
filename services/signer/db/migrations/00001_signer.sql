-- +goose Up
-- One row per key in the HSM, which keeps the private half. purpose says what the key may sign: the treasury key
-- (label "treasury") signs transactions, a deposit key ("dep:<account_id>") signs authorizations. Addresses are
-- checksummed hex. Timestamps come from the service's clock, so there are no defaults.
create table keys (
  label      text primary key,
  address    text not null unique,
  purpose    text not null check (purpose in ('treasury', 'deposit')),
  created_at timestamptz not null
);

-- The recipients a USDC transfer may pay. Start-up makes it equal to DRIZZLE_SIGNER_ALLOWED_RECIPIENTS, so the table
-- shows what the running signer allows.
create table allow_list (
  address  text primary key,
  added_at timestamptz not null
);

-- Every signing request that carried an idempotency key, signed or refused; never updated or deleted. request is the
-- request as protobuf, compared byte for byte with a repeat. response is what a signed request returned and a repeat
-- returns again: a new HSM signature would differ, so a request is never signed twice. reason is a refusal's reason.
create table sign_log (
  idempotency_key text primary key,
  method          text not null check (method in ('SignTransaction', 'SignTransferAuthorization')),
  key_label       text not null,
  request         bytea not null,
  response        bytea,
  reason          text,
  created_at      timestamptz not null,
  check ((response is null) <> (reason is null))
);

grant select, insert on keys, sign_log to signer_app;
grant select, insert, delete on allow_list to signer_app;

-- +goose Down
drop table sign_log, allow_list, keys;
