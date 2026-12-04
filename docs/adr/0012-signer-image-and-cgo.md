---
status: accepted
---

# Signer on debian-slim, cgo behind a build tag

The `signer` service links `miekg/pkcs11` (cgo) and loads `libsofthsm2.so`, so its image is built on `debian-slim` with SoftHSM2 and OpenSSL, natively for each architecture. Every other service stays distroless and cross-compiled. The HSM code lives in `services/signer/internal/hsm` behind a `softhsm` build tag, so the default build and `make test` stay pure Go and pass on a machine with no C compiler. Tagged tests run only in Linux containers (`make test-int`, CI). `make lint` runs with the `integration` tag (set in `.golangci.yml`) but cannot see `softhsm` code without cgo, so the signer test container installs the pinned `golangci-lint` and lints `./services/signer/...` with `softhsm,integration` before it runs the tests.

SoftHSM2 returns a raw 64-byte `r||s` signature and does not normalise `s`; about half of its signatures have a high `s`, which Ethereum rejects. go-ethereum has no helper to derive the recovery id `v` for an outside signature. The signer sets `s = n - s` when `s` is high, then tries `v` = 0 and 1 and keeps the one that recovers the key's address. A test covers both a high-`s` and a low-`s` signature.

## Considered Options

- **Distroless with copied libraries:** possible (the shared libraries can be copied onto `distroless/cc`), but fragile. Rejected.
- **Alpine (musl):** untested with `miekg/pkcs11`. Rejected for now.
- **MinGW on developer machines:** a tool install on every machine for one package. Rejected.
- **A pure-Go PKCS#11 client or a software signer:** kept as the fallback if SoftHSM2 fails the signing spike on a given architecture.

## Consequences

SoftHSM2 on arm64 is unconfirmed (the evidence is an upstream report on OpenSSL 3, amd64). It is verified when an arm64 build first runs. The image is larger than distroless, which does not count against the 128 MB memory limit.
