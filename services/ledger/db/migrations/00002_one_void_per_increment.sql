-- +goose Up
alter table hold_events add column voids_key text check (voids_key is null or kind = 'reverse');
create unique index hold_events_one_void_per_increment on hold_events (hold_id, voids_key) where voids_key is not null;

-- +goose Down
alter table hold_events drop column voids_key;
