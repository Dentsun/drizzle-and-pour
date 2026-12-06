-- +goose Up
-- The simulator's own state (ADR 0033): lifecycle IDs, STANs, what it sent and what the control API answered, so a
-- restart loses nothing. Timestamps come from the service's clock, so there are no defaults.

-- Sequences survive a restart and are never reused. A gap is harmless; a repeat would reuse a lifecycle ID.
create sequence lifecycle_id_seq minvalue 1 start 1;
-- A STAN is six digits, so it wraps. The dedupe key also holds DE7, which keeps a wrapped STAN apart.
create sequence stan_seq minvalue 1 maxvalue 999999 cycle;

-- The scripted merchants. DE42 is the ID padded to 15 characters.
create table merchants (
  merchant_id text primary key check (merchant_id ~ '^\S(.*\S)?$' and length(merchant_id) <= 15),
  name        text not null check (length(name) <= 40),
  mcc         text not null check (mcc ~ '^[0-9]{4}$')
);
insert into merchants (merchant_id, name, mcc) values
  ('SIMCOFFEE000001', 'CORNER COFFEE SF', '5814'),
  ('SIMGROCER000001', 'FRESH MARKET SF', '5411'),
  ('SIMCASINO000001', 'LUCKY CASINO LV', '7995'),
  ('SIMHOTEL0000001', 'GRAND HOTEL SF', '7011');

-- One row per 0100 the simulator sent. The card number is kept in the clear because the 0100 is built from it again for
-- a retransmission (ADR 0033). transmitted_at is DE7, stan is DE11, so a resend is the same message byte for byte.
create table authorizations (
  lifecycle_id   text primary key check (lifecycle_id ~ '^[0-9]{15}$'),
  pan            text not null,
  expiry         text not null,
  merchant_id    text not null references merchants (merchant_id),
  amount_minor   bigint not null check (amount_minor >= 0),
  currency       text not null check (currency ~ '^[0-9]{3}$'),
  auth_type      text not null check (auth_type in ('FIN', 'EST')),
  acquirer_id    text not null,
  stan           text not null check (stan ~ '^[0-9]{6}$'),
  transmitted_at text not null check (transmitted_at ~ '^[0-9]{10}$'),
  status         text not null check (status in ('sent', 'answered', 'timed_out')),
  response_code  text,
  approval_code  text,
  created_at     timestamptz not null,
  updated_at     timestamptz not null
);

-- One row per 0400. A reversal rebuilds DE90 from its authorization, so it holds only its own message identity.
create table reversals (
  lifecycle_id    text not null references authorizations (lifecycle_id),
  stan            text not null check (stan ~ '^[0-9]{6}$'),
  transmitted_at  text not null check (transmitted_at ~ '^[0-9]{10}$'),
  new_total_minor bigint check (new_total_minor >= 0),
  reason          text not null check (reason in ('merchant', 'timeout')),
  status          text not null check (status in ('sent', 'answered', 'unanswered')),
  response_code   text,
  created_at      timestamptz not null,
  updated_at      timestamptz not null,
  primary key (lifecycle_id, stan)
);

-- The control API's stored replies, keyed by Idempotency-Key within a scope (method and path). A claim has no status
-- until its reply is stored; only 2xx replies are kept.
create table idempotency_replies (
  scope        text not null,
  key          text not null,
  fingerprint  bytea not null,
  status_code  integer,
  body         bytea,
  claimed_at   timestamptz not null,
  primary key (scope, key)
);

grant select on merchants to network_sim_app;
grant select, insert on authorizations, reversals to network_sim_app;
grant update (status, response_code, approval_code, updated_at) on authorizations to network_sim_app;
grant update (status, response_code, updated_at) on reversals to network_sim_app;
grant select, insert, delete on idempotency_replies to network_sim_app;
grant update (status_code, body, claimed_at) on idempotency_replies to network_sim_app;
grant usage on sequence lifecycle_id_seq, stan_seq to network_sim_app;

-- +goose Down
drop table idempotency_replies, reversals, authorizations, merchants;
drop sequence stan_seq, lifecycle_id_seq;
