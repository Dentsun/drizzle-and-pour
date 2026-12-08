# signer

Core service. Milestone M4.

## Job

Holds keys in SoftHSM2 and signs for `treasury` only. Keys never leave the HSM. It signs only what it has decoded and allowed: a call it cannot read is never signed, and a repeated request gets the stored signature, not a new one.

## Interfaces

- **Serves:** gRPC on `DRIZZLE_SIGNER_ADDR` (default `127.0.0.1:9141`): `CreateKey`, `GetAddress`, `SignTransaction` (EIP-1559 fields), `SignTransferAuthorization` (EIP-3009 fields). The shapes are frozen in `proto/drizzle/signer/v1`.
  - Mutual TLS only (ADR 0083): a caller must present a certificate from `DRIZZLE_SIGNER_TLS_CLIENT_CA`'s CA whose DNS SAN is `treasury`. No certificate, another CA or another name is refused at the handshake; a plaintext call gets no answer. The signer is the one internal link that is not plaintext.
  - A refusal is `PermissionDenied` with a `SignerError` whose reason is `TOKEN_NOT_ALLOWED`, `RECIPIENT_NOT_ALLOWED`, `OVER_CAP`, `UNKNOWN_KEY`, `MALFORMED` or `KEY_REUSED`. A missing label, purpose or idempotency key is `InvalidArgument`; an HSM failure is `Unavailable` (retry).
  - `SignTransferAuthorization` returns `r || s || v` with `v` as 27 or 28, the form the token's `transferWithAuthorization` takes. `SignTransaction` returns the encoded, signed transaction and its hash.
- **Calls:** The HSM over PKCS#11.
- **Events:** None.

## What it signs

`SignTransaction` takes the treasury key only and allows exactly three transactions, each with zero value and the configured chain ID:

1. To the token, `transfer(r, a)` with `r` in `DRIZZLE_SIGNER_ALLOWED_RECIPIENTS` and `a` at most `DRIZZLE_SIGNER_CAP_MINOR` cents (in base units, `a <= cap * 10_000`).
2. To the token, `transferWithAuthorization` whose `to` is the treasury (submitting a sweep).
3. From the treasury to itself with no data (cancelling a nonce).

Anything else is refused: another contract, any value, an unknown function, call data with trailing bytes or dirty padding (decoded arguments are packed again and must match byte for byte), a deposit key.

`SignTransferAuthorization` takes deposit keys only. The authorization's `from` must be the key's address and its `to` the treasury key's; the digest uses the configured domain (`DRIZZLE_SIGNER_EIP712_NAME` and `_VERSION`, `DRIZZLE_CHAIN_ID`, `DRIZZLE_USDC_ADDRESS`).

Keys: the treasury key has label `treasury` and purpose treasury, and no other label may have that purpose; deposit keys are `dep:<account_id>`. `CreateKey` for an existing label returns that key (another purpose is `KEY_REUSED`).

## Idempotency

Each mutating call takes an advisory lock (on the label, or on the idempotency key) in its transaction, so repeats and concurrent calls take turns and the HSM is asked once.

- `CreateKey` is idempotent by label. If the HSM already holds the label but the database does not (a crash between the two), the key is adopted: its address is read back from a signature.
- Both signing calls are idempotent by `idempotency_key` (`<intent_key>:<attempt>`). The request is stored as protobuf; a repeat with the same bytes returns the stored response (or the same refusal), a different one is `KEY_REUSED`. ECDSA from the HSM is randomized, so signing again would give another transaction hash.

## Data

- `keys`: label, address, purpose.
- `allow_list`: the transfer recipients. Start-up makes it equal to `DRIZZLE_SIGNER_ALLOWED_RECIPIENTS`, so it shows what the running signer allows; the environment is the source.
- `sign_log`: every signing request with an idempotency key, signed or refused, append-only (`signer_app` may only select and insert): method, key label, the request, and the response or the refusal reason.

## Configuration

`DRIZZLE_SIGNER_ADDR`, `DRIZZLE_SIGNER_PG_*` (role `signer_app`), `DRIZZLE_CHAIN_ID` (31337), `DRIZZLE_USDC_ADDRESS`, `DRIZZLE_SIGNER_ALLOWED_RECIPIENTS` (Anvil account 4), `DRIZZLE_SIGNER_CAP_MINOR` (10000000 cents), `DRIZZLE_SIGNER_EIP712_NAME` and `_VERSION` (`USDC`, `2`), and the HSM: `DRIZZLE_HSM_LIB`, `DRIZZLE_HSM_TOKEN` (`drizzle`), `DRIZZLE_HSM_PIN` (required). The image initializes an empty token with `DRIZZLE_HSM_SO_PIN`. PINs come from the environment only. TLS, all required (`make certs` writes the dev files to `deploy/certs/dev`): `DRIZZLE_SIGNER_TLS_CERT` and `_KEY` (the signer's certificate, named `signer`, `localhost` and `127.0.0.1`) and `DRIZZLE_SIGNER_TLS_CLIENT_CA`.

## Running and testing

- Image: `make signer-image` (`deploy/docker/signer.Dockerfile`: Debian slim, SoftHSM2, a cgo build for the build machine's architecture). Keep `/var/lib/signer-tokens` on a volume: the token holds the keys. A binary built without the `softhsm` tag compiles but refuses to start.
- In the stack: `compose.services.yml` runs it as `signer` on `127.0.0.1:9141`, with the token on the named volume `signer-tokens` (removed by `make down` when `services` is among the `STACKS`, together with Postgres, which holds the `keys` rows) and the placeholder PINs `signer-dev-pin` and `signer-dev-so-pin` unless `DRIZZLE_HSM_PIN` and `DRIZZLE_HSM_SO_PIN` are set. It is the one service that is a container in both end-to-end modes: `make host-stack` starts it beside Anvil for the host-process run, and treasury's boot waits for it to be healthy. `make up` and `make host-stack` run `make certs` first; Compose's one-shot `certs-init` copies `deploy/certs/dev` (owner-only, ADR 0117) into the named volume `signer-certs`, owned by `signer` (10001) and mounted read-only at `/certs`, and the health check is `probe` with treasury's certificate making a gRPC health check (a bare TCP check would pass a signer that refuses everyone).
- Unit tests (`make test`): `internal/policy` (every shape and refusal), `internal/keys`, `internal/config`. The mTLS rules are tested in `platform/mtls` (`TestMTLS_*`), and `TestStack_SignerRejectsPlaintext` (`test/e2e`) checks the running container.
- Integration tests on the host (Postgres by testcontainers, in-memory keys from `internal/signertest`): `go test -tags integration -run <Name> ./services/signer/internal/service`.
- HSM tests: `make test-int-signer` runs `internal/hsm` in the `hsmtest` container against the Compose Anvil and its token: a transfer, a sweep's authorization and its submission, and a nonce cancel, each signed by SoftHSM2 and mined.
- arm64: `make signer-image-arm64` builds the image for `linux/arm64` under QEMU (compiled natively inside it), and `make test-int-signer-arm64` runs the same HSM tests in an arm64 container, plus `TestSignerImage_ArchIsArm64`. Details in `deploy/docker/README.md`.

## Failure modes

- Opaque digest: never signed. The call is decoded and checked: USDC contract only, approved recipient, under the cap.
- HSM down: `Unavailable`; signing retries upstream and nothing is submitted unsigned.
- Signature malleability: `s` is normalised to the low half and the recovery ID found by address recovery.
- Lost token volume: the `keys` rows outlive the keys. Signing then fails until the keys are restored; never recreate a label by hand.

## Layout

- `cmd/signer/`: the binary's entry point; `hsm.go` (tag `softhsm`) opens the HSM.
- `internal/policy`: decoding and the allow-list, pure Go. `internal/keys`: the key-store interface and the signing steps on it. `internal/hsm`: the PKCS#11 implementation (tag `softhsm`). `internal/service`: the gRPC server and its database. `internal/signertest`: test harness.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
