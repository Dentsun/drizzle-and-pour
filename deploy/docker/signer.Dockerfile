# The signer's image. Build from the repository root:
#   docker build -f deploy/docker/signer.Dockerfile .
# Unlike go-service.Dockerfile it builds with cgo and the softhsm tag, so it compiles for the build machine's own
# architecture (no cross-compiling), and it runs on Debian slim with SoftHSM2. Both base images and the softhsm2 package
# are multi-arch, so `make signer-image-arm64` (buildx, --platform linux/arm64) builds the binary natively in an
# emulated arm64 container with no per-architecture arguments.

FROM golang:1.25.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -tags softhsm -trimpath -ldflags="-s -w" -o /out/signer ./services/signer/cmd/signer && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/probe ./deploy/docker/probe

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends softhsm2 \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 10001 --no-create-home signer \
 && mkdir -p /var/lib/signer-tokens && chown signer /var/lib/signer-tokens \
 && printf 'directories.tokendir = /var/lib/signer-tokens/\nobjectstore.backend = file\nlog.level = ERROR\n' > /etc/signer-softhsm2.conf
COPY --from=build /out/signer /signer
COPY --from=build /out/probe /probe
COPY deploy/docker/signer-entrypoint.sh /entrypoint.sh
USER signer
# The token holds the keys: keep it on a volume, or a new container loses every key its database still lists.
VOLUME /var/lib/signer-tokens
# Its own SoftHSM2 config, so the token directory is the one this user owns, whatever the package's defaults are.
ENV SOFTHSM2_CONF=/etc/signer-softhsm2.conf \
    DRIZZLE_SIGNER_ADDR=0.0.0.0:9141 \
    DRIZZLE_HSM_TOKEN=drizzle
EXPOSE 9141
ENTRYPOINT ["/bin/sh", "/entrypoint.sh"]
