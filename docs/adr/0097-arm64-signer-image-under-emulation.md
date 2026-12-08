---
status: accepted
---

# arm64 signer image under emulation

## Context

Decided by Denton, 2026-12-07: the arm64 signer image is checked locally under emulation, and no multi-arch manifest is pushed yet. Extends ADR 0012 (the signer image is built per architecture).

The hosted target runs on an ARM VM, and the signer holds keys through SoftHSM. The signer has to be shown to run as an ARM binary, not only as an amd64 binary. The signer is a cgo build, so the image builds natively inside the container rather than cross-compiling on amd64.

## Considered Options

- **Build and test on real ARM hardware:** rejected for this sprint. No ARM machine is available for checks.
- **A multi-arch manifest now:** rejected. The manifest is needed for the hosted run, which is sprint 5.
- **Build the arm64 image with buildx under QEMU emulation, and run the sign tests inside it (chosen).**

## Decision

- `make signer-image-arm64` builds with `docker buildx build --platform linux/arm64 --load`.
- The arm64 image builds its binary natively inside the container, with the Go toolchain and the SoftHSM packages chosen for that architecture. The cgo signer is not cross-compiled on amd64.
- `make test-int-signer-arm64` runs the existing SoftHSM sign tests in an arm64 container under emulation. The existing tests are unchanged.
- One check is added inside the container: the machine reports aarch64, and the signer binary is an ARM64 ELF file.
- No multi-arch manifest is pushed.

## Consequences

- Emulated builds and tests are slow, so they run at a Docker check, not in `make test`.
- Emulation can hide timing problems. A check on real ARM hardware belongs to the hosted sprint.
- The amd64 signer tests still run, so the amd64 image is not weakened.
