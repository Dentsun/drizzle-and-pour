---
status: accepted
---

# Anvil and HSM test images

The chain stack (`deploy/compose/compose.chain.yml`) runs Anvil from `ghcr.io/foundry-rs/foundry:v1.10.1` with chain id 31337 and a 256 MB limit. That tag is the latest stable release on the Foundry GitHub releases page (26 Nov 2026), and its multi-arch manifest (amd64 and arm64) exists on ghcr. The same image supplies `cast`, which is how a mined transaction is checked by hand.

The `softhsm`-tagged tests run in `services/signer/Dockerfile.hsmtest`, built on `golang:1.25.4-bookworm` (Docker Hub, the Go version this repo is developed with) with Debian's `softhsm2` package (2.6.1 on OpenSSL 3.0). `make test-int` starts Anvil, builds that image and runs it on the Compose network, so the tests reach Anvil as `http://anvil:8545`. Anvil is published on 127.0.0.1 only, because it accepts `anvil_setBalance` and impersonation from anyone who can reach it. The run also executes `go vet` with the tags.

The spike result: SoftHSM2 2.6.1 on OpenSSL 3 accepts a secp256k1 key pair (`CKA_EC_PARAMS` OID 1.3.132.0.10 on the public template) and signs with `CKM_ECDSA` on amd64. In 20 signatures 8 had a high `s` and 12 a low `s`; every one, after the ADR 0012 fix, was mined by Anvil with status 1 and the HSM address as sender.

## Considered Options

- **Anvil from a locally installed Foundry:** a tool install on every machine. Rejected.
- **`ghcr.io/foundry-rs/foundry:latest` or `stable`:** moves without notice. Rejected; the tag is pinned and bumped by hand.
- **Alpine as the test base:** musl is untested with `miekg/pkcs11` (ADR 0012). Rejected.
- **A prebuilt SoftHSM image from a third party:** unvetted. Rejected; the Debian package is built from a base we already pin.

## Consequences

The test token's PINs in the Dockerfile are throwaway values for an empty token that exists only inside the test container. arm64 is still unverified (ADR 0012). `golangci-lint` was also run with the tags inside this image once by hand; a CI job must do the same on Linux.
