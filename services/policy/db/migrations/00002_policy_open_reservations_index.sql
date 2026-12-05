-- +goose Up
-- Backs the stuck-reservation gauge: it counts only the reservations still open, oldest first.
create index reservations_open_created_at on reservations (created_at) where status = 'reserved';

-- +goose Down
drop index reservations_open_created_at;
