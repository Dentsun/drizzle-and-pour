# One image recipe for every Go service (ADR 0057). Build from the repository root:
#   docker build -f deploy/docker/go-service.Dockerfile --build-arg SERVICE=ledger .
# SERVICE_DIR is services (the default), sims or apps. `--target migrate --build-arg GOOSE_VERSION=...` builds the one-shot
# image instead: the migrations, plus drizzlectl and scripts/demo.sh for the nightly reset's seed (deploy/hosted/jobs).
# The service image is last, so it is what a build without --target makes.

# goose needs Go 1.26 or newer (see the Makefile), which `go install` downloads when asked to.
FROM --platform=$BUILDPLATFORM golang:1.25.4-bookworm AS goose
ARG GOOSE_VERSION
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOBIN=/out go install github.com/pressly/goose/v3/cmd/goose@${GOOSE_VERSION}

# The module and its source, which the service build and drizzlectl's share. It runs on the build machine and
# cross-compiles for the target's OS and architecture, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.25.4-bookworm AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .

FROM source AS drizzlectl
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/drizzlectl ./apps/drizzlectl/cmd/drizzlectl

# Only the migration files, so the migrate image does not carry the services' code.
FROM debian:bookworm-slim AS migrations
WORKDIR /src
COPY services services
COPY sims sims
RUN mkdir /out && find services sims -path '*/db/migrations/*.sql' -exec cp --parents {} /out \;

FROM debian:bookworm-slim AS migrate
COPY --from=goose /out/goose /usr/local/bin/goose
COPY --from=drizzlectl /out/drizzlectl /usr/local/bin/drizzlectl
WORKDIR /app
COPY scripts/migrate.sh scripts/demo.sh scripts/
COPY --from=migrations /out/ ./
ENTRYPOINT ["bash", "scripts/migrate.sh"]

FROM source AS build
ARG TARGETOS
ARG TARGETARCH
ARG SERVICE
ARG SERVICE_DIR=services
RUN test -n "$SERVICE" || { echo 'set --build-arg SERVICE=<name>' >&2; exit 1; }
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/service ./${SERVICE_DIR}/${SERVICE}/cmd/${SERVICE} && \
    go build -trimpath -ldflags="-s -w" -o /out/probe ./deploy/docker/probe

FROM gcr.io/distroless/static-debian12:nonroot AS service
COPY --from=build /out/service /service
COPY --from=build /out/probe /probe
ENTRYPOINT ["/service"]
