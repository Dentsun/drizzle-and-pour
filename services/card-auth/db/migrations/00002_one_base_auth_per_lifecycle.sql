-- +goose Up
-- One base authorization per lifecycle. The ledger keys a hold by lifecycle alone, so a second base authorization
-- would be handed the first one's hold and approved with nothing reserved. A declined row leaves the index, so a
-- retry after a decline may use a new STAN; every other state stays in it, because a void releases the whole hold.
create unique index auth_messages_one_base_auth_idx on auth_messages (lifecycle_id)
  where kind = 'auth' and (status <> 'done' or response_code = '00');

-- +goose Down
drop index auth_messages_one_base_auth_idx;
