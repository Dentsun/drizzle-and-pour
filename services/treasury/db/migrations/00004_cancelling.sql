-- +goose Up
-- cancelling is an unverified transfer whose operator-sent cancel is in flight on the same nonce; it is not final.
alter table transfers drop constraint transfers_status_check;
alter table transfers add constraint transfers_status_check
  check (status in ('intent', 'submitted', 'confirmed', 'failed', 'cancelled', 'unverified', 'cancelling'));

-- +goose Down
alter table transfers drop constraint transfers_status_check;
alter table transfers add constraint transfers_status_check
  check (status in ('intent', 'submitted', 'confirmed', 'failed', 'cancelled', 'unverified'));
