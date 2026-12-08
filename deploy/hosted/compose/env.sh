# Sourced by install.sh, nightly.sh and check.sh (never run on its own): where the repository and the Secrets are, and
# the one docker compose command every script uses, so what cron runs is what the check runs.
#   HOSTED_SECRETS_DIR  the files `make hosted-secrets` writes (default deploy/hosted/.secrets)
#   DRIZZLE_DOMAIN      the hosted name's suffix (default localhost, which Caddy signs with its own CA)
# The caller's $0 is a script in this directory.

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
SECRETS=${HOSTED_SECRETS_DIR:-$ROOT/deploy/hosted/.secrets}
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-drizzle-and-pour}
export DRIZZLE_DOMAIN=${DRIZZLE_DOMAIN:-localhost}
# The migrate image's build argument; the Makefile's value is the single source.
GOOSE_VERSION=$(sed -n 's/^GOOSE_VERSION *:= *//p' "$ROOT/Makefile")
export GOOSE_VERSION

# Every stack `make demo` runs, with the project directory deploy/compose so relative paths in every file mean what they
# mean there. The Secrets' env files carry the passwords and keys, so no development default survives.
COMPOSE="docker compose --project-directory $ROOT/deploy/compose --env-file $SECRETS/pg.env --env-file $SECRETS/app.env"
for s in postgres kafka temporal obs chain services; do COMPOSE="$COMPOSE -f $ROOT/deploy/compose/compose.$s.yml"; done
COMPOSE="$COMPOSE -f $ROOT/deploy/hosted/compose/compose.hosted.yml"

die() { printf '%s: %s\n' "$(basename "$0")" "$*" >&2; exit 1; }
