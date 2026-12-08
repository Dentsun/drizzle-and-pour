-- name: AccountExists :one
select exists (select 1 from accounts where id = @id);

-- name: InsertBankTransfer :one
-- No row back means the ID is already stored. A second return of one deposit fails on the unique return_of instead.
insert into bank_transfers (bank_transfer_id, kind, account_id, amount_minor, return_of)
values (@bank_transfer_id, @kind, @account_id, @amount_minor, sqlc.narg(return_of))
on conflict (bank_transfer_id) do nothing
returning bank_transfer_id;

-- name: GetBankTransfer :one
select bank_transfer_id, kind, account_id, amount_minor, return_of, status from bank_transfers where bank_transfer_id = @bank_transfer_id;

-- name: LockBankTransfer :one
-- Held while the ledger posting runs, so a concurrent delivery of the same message waits and then finds it applied.
select bt.status, bt.account_id, a.ledger_account_id
  from bank_transfers bt join accounts a on a.id = bt.account_id
 where bt.bank_transfer_id = @bank_transfer_id
   for update of bt;

-- name: MarkBankTransferApplied :exec
update bank_transfers set status = 'applied' where bank_transfer_id = @bank_transfer_id;
