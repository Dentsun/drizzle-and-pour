-- +goose Up
-- Run as the table owner, like 00001. Set at sign-up only (ADR 0096); accounts_app already has select and insert on customers.
alter table customers add column display_name text check (display_name is null or char_length(display_name) between 1 and 100);

-- +goose Down
alter table customers drop column display_name;
