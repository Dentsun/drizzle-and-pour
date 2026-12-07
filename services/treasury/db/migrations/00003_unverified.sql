-- +goose Up
-- unverified is a transfer whose result treasury cannot check; it ends with transfer.failed{unverified}.
alter table transfers drop constraint transfers_status_check;
alter table transfers add constraint transfers_status_check
  check (status in ('intent', 'submitted', 'confirmed', 'failed', 'cancelled', 'unverified'));

-- +goose Down
alter table transfers drop constraint transfers_status_check;
alter table transfers add constraint transfers_status_check
  check (status in ('intent', 'submitted', 'confirmed', 'failed', 'cancelled'));
