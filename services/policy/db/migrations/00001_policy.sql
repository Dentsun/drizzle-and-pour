-- +goose Up
-- Run as the table owner. The policy_app role is created by deploy/compose/postgres/init/04-policy-role.sh (and by the
-- test harness) and gets only what the service needs: nothing here is deleted, and the facts a row was built from
-- (amount, usage_date) never change.

-- shortcut: inbox rows are never deleted; the daily prune job that also covers the outbox tables is not built yet (ADR 0044).
create table inbox (
  consumer     text        not null,
  event_id     uuid        not null,
  processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);
comment on table inbox is 'One row per event a consumer has applied. Rows are never pruned yet; the daily prune job is not built (ADR 0044).';

-- The read model of who may spend, built from card.* and agent.* events alone. source_id is the card's or the agent's ID.
-- For an agent, ledger_account_id is its sub-account and the limits and lists are the agent's.
create table spenders (
  id                  uuid primary key default uuidv7(),
  kind                text   not null check (kind in ('card', 'agent')),
  source_id           uuid   not null,
  account_id          uuid   not null,
  ledger_account_id   uuid   not null,
  -- Kept after an agent closes (its closing event carries none), so ResolveCard still finds a late clearing's card.
  pan_hmac            bytea  unique check (octet_length(pan_hmac) = 32),
  expiry              text   check (expiry ~ '^[0-9]{4}$'),
  status              text   not null check (status in ('pending', 'active', 'frozen', 'closing', 'closed')),
  per_txn_limit_minor bigint not null check (per_txn_limit_minor between 1 and 999999999999),
  daily_limit_minor   bigint not null check (daily_limit_minor between 1 and 999999999999),
  blocked_mccs        text[] not null default '{}',
  allowed_merchants   text[] not null default '{}',
  expires_at          timestamptz,
  -- An agent event older than this is ignored. Cards carry no version: one card's events share a partition, so they arrive in order.
  version             bigint not null default 0,
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now(),
  unique (kind, source_id)
);

-- The daily-limit counter: what the spender's reservations count against one UTC day.
create table limit_usage (
  spender_id uuid   not null references spenders(id),
  usage_date date   not null,
  used_minor bigint not null default 0 check (used_minor >= 0),
  primary key (spender_id, usage_date)
);

-- One row per authorization message (lifecycle ID plus DE11), so an incremental reserves its own amount.
-- amount_minor is what was reserved and never changes; open_minor is the part still reserved. A release lowers
-- limit_usage and open_minor together; a commit lowers open_minor only, because the money stays counted (ADR 0044).
create table reservations (
  id           uuid primary key default uuidv7(),
  spender_id   uuid   not null references spenders(id),
  lifecycle_id text   not null,
  stan         text   not null,
  amount_minor bigint not null check (amount_minor between 1 and 999999999999),
  open_minor   bigint not null check (open_minor between 0 and amount_minor),
  -- The UTC day the amount was counted in, so a release lowers that day's counter.
  usage_date   date   not null,
  status       text   not null default 'reserved' check (status in ('reserved', 'committed', 'released')),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  unique (lifecycle_id, stan),
  check ((status = 'reserved') = (open_minor > 0))
);

-- One decision per authorization message, kept with the rule results that produced it.
create table decisions (
  id           uuid primary key default uuidv7(),
  lifecycle_id text  not null,
  stan         text  not null,
  spender_id   uuid  references spenders(id),
  approved     boolean not null,
  reason       text  not null,
  rule_results jsonb not null,
  created_at   timestamptz not null default now(),
  unique (lifecycle_id, stan)
);

revoke all on all tables in schema public from policy_app;
grant select, insert on inbox, spenders, limit_usage, reservations, decisions to policy_app;
grant update (account_id, ledger_account_id, pan_hmac, expiry, status, per_txn_limit_minor, daily_limit_minor, blocked_mccs,
              allowed_merchants, expires_at, version, updated_at) on spenders to policy_app;
grant update (used_minor) on limit_usage to policy_app;
grant update (open_minor, status, updated_at) on reservations to policy_app;

-- +goose Down
drop table decisions, reservations, limit_usage, spenders, inbox;
