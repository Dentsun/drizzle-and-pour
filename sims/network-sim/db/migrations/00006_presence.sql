-- +goose Up
-- The entry mode (DE22) each 0100 carries, kept so a resend is the same message and the day cut can price by card
-- presence (ADR 0100): 071 for a tap at a terminal (card present), 081 for a payment through the acquirer API (card not
-- present). Every row from before it was a tap.
alter table authorizations add column presence text not null default '071' check (presence in ('071', '081'));

-- +goose Down
alter table authorizations drop column presence;
