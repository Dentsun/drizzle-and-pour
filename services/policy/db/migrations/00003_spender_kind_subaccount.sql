-- +goose Up
-- Drizzle calls its sub-wallets sub-accounts (ADR 0077). The rows change before the new check, which old rows would fail.
alter table spenders drop constraint spenders_kind_check;
update spenders set kind = 'subaccount' where kind = 'agent';
alter table spenders add constraint spenders_kind_check check (kind in ('card', 'subaccount'));

-- +goose Down
alter table spenders drop constraint spenders_kind_check;
update spenders set kind = 'agent' where kind = 'subaccount';
alter table spenders add constraint spenders_kind_check check (kind in ('card', 'agent'));
