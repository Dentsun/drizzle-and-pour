-- +goose Up
-- A Release that finds no reservation leaves a tombstone: a released row for (lifecycle_id, stan) with no spender and
-- amount 0, so the Authorize it overtook reserves nothing (ADR 0116). usage_date is the day the release arrived.
alter table reservations
  alter column spender_id drop not null,
  drop constraint reservations_amount_minor_check,
  add constraint reservations_amount_minor_check check (amount_minor between 0 and 999999999999),
  add constraint reservations_tombstone_check check ((spender_id is null) = (amount_minor = 0) and (spender_id is not null or status = 'released'));
comment on column reservations.spender_id is 'Null only on a tombstone: a release that arrived before its authorize.';

-- +goose Down
delete from reservations where spender_id is null;
alter table reservations
  drop constraint reservations_tombstone_check,
  drop constraint reservations_amount_minor_check,
  add constraint reservations_amount_minor_check check (amount_minor between 1 and 999999999999),
  alter column spender_id set not null;
comment on column reservations.spender_id is null;
