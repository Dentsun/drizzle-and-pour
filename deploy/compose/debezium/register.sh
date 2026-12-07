#!/usr/bin/env bash
# Registers every outbox connector with Kafka Connect. PUT creates or updates, so this can be re-run; curl retries
# until Connect answers. `make connectors` runs it from the host (CONNECT_URL set to the published port) and the
# `connectors` job of compose.services.yml runs it inside the network.
set -euo pipefail
dir=$(cd "$(dirname "$0")" && pwd)
url=${CONNECT_URL:-http://localhost:${DRIZZLE_CONNECT_PORT:-19083}}

# Every service that publishes events: connector name, then its file.
while read -r name file; do
  echo "connector: $name"
  curl -fsS --retry 10 --retry-connrefused --retry-delay 3 -X PUT -H 'Content-Type: application/json' \
    --data @"$dir/$file" "$url/connectors/$name/config" >/dev/null
done <<'LIST'
outbox-ledger outbox.json
outbox-accounts outbox-accounts.json
outbox-card-auth outbox-card-auth.json
outbox-pour outbox-pour.json
outbox-recon outbox-recon.json
outbox-treasury outbox-treasury.json
LIST
