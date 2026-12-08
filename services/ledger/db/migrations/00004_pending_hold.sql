-- +goose Up
-- pending: a void of an increment arrived before any hold. The row holds nothing and carries the increment's tombstone;
-- the late base authorization takes it over (active), or a base release ends it (reversed).
alter table holds drop constraint holds_status_check;
alter table holds add constraint holds_status_check check (status in ('pending', 'active', 'captured', 'reversed', 'expired'));

-- +goose Down
update holds set status = 'reversed' where status = 'pending';
alter table holds drop constraint holds_status_check;
alter table holds add constraint holds_status_check check (status in ('active', 'captured', 'reversed', 'expired'));
