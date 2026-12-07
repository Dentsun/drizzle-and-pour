# signer

Core service. Milestone M4.

## Job

Holds keys in SoftHSM2 and signs for `treasury` only. Keys never leave the HSM.

## Interfaces

- **Serves:** gRPC: `CreateKey`, `GetAddress`, `SignTransaction` (EIP-1559 fields), `SignTransferAuthorization` (EIP-3009 fields).
  - A refusal is `PermissionDenied` with a `SignerError` whose reason is `TOKEN_NOT_ALLOWED`, `RECIPIENT_NOT_ALLOWED`, `OVER_CAP`, `UNKNOWN_KEY`, `MALFORMED` or `KEY_REUSED`. Signing is idempotent by `idempotency_key` (`<intent_key>:<attempt>`): a repeat returns the stored signature. The shapes are frozen in `proto/drizzle/signer/v1`.
- **Calls:** The HSM over PKCS#11.
- **Events:** None.

## Data

`keys` (label, address, purpose), `allow_list`, `sign_log` (every request, approved or refused).

## Failure modes

- Opaque digest: never signed. The call is decoded and checked: USDC contract only, approved recipient, under the cap.
- HSM down: signing retries upstream; nothing is submitted unsigned.
- Signature malleability: `s` is normalised to the low half and the recovery ID found by address recovery.

## Layout

- `cmd/signer/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
