-- +goose Up
-- Each record's interchange, set when its day is cut and never changed after (ADR 0099): a purchase's fee, a refund's
-- take-back. A later refund's take-back is worked out from these stored values, so a mode change never alters it. NULL
-- means the day is not cut yet, or the row was cut before this migration (it then counts as 0).
alter table clearing_records add column interchange_minor bigint check (interchange_minor between 0 and amount_minor);
grant update (interchange_minor) on clearing_records to network_sim_app;

-- +goose Down
revoke update (interchange_minor) on clearing_records from network_sim_app;
alter table clearing_records drop column interchange_minor;
