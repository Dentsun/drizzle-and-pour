# deploy/docker

Dockerfiles for the Go services.

| File | Builds |
| --- | --- |
| `go-service.Dockerfile` | Every service except the signer, from one build argument. Distroless, no cgo. With `--target migrate`, the one-shot image instead: goose and the migrations, plus drizzlectl and `scripts/demo.sh` for the nightly reset's seed (`deploy/hosted/jobs`). |
| `signer.Dockerfile` | The signer: cgo, the `softhsm` tag, Debian slim with SoftHSM2. `signer-entrypoint.sh` starts it. |
| `probe/` | `/probe`, the health-check binary each image carries. |

## The arm64 signer image

The hosted target is an ARM VM, so the signer is checked as an ARM binary (ADR 0097).

- `make signer-image-arm64` runs `docker buildx build --platform linux/arm64 --load`. The Go toolchain and SoftHSM2 come from multi-arch base images, so the cgo binary is compiled natively inside an emulated (QEMU) arm64 build, never cross-compiled on amd64. The target then runs the image and fails unless `uname -m` is `aarch64` and the ELF machine of `/signer` is `EM_AARCH64`.
- `make test-int-signer-arm64` runs the same `TestSignerHSM_*` tests as `make test-int-signer`, in an arm64 container, against the Compose Anvil (which stays amd64). It sets `DRIZZLE_EXPECT_ARCH=arm64`, which turns on `TestSignerImage_ArchIsArm64` (the machine is `aarch64`, and a signer built in that container is `EM_AARCH64`); the amd64 run skips that test. Emulation is slow, so the go test timeout is 20 minutes.
- No multi-arch manifest is pushed; that belongs to the hosted run. Emulation can hide timing problems, so a run on real ARM hardware comes later.
- Needs Docker buildx and QEMU binfmt handlers for arm64 (Docker Desktop has both). `docker buildx ls` should list `linux/arm64`.
