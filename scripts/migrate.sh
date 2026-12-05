#!/usr/bin/env bash
# Usage: migrate.sh [goose command, default "up"]
# Runs goose over every services/<name>/db/migrations and sims/<name>/db/migrations that holds .sql files, against that
# component's database (network-sim maps to network_sim).
set -euo pipefail
cd "$(dirname "$0")/.."

host=${DRIZZLE_PG_HOST:-localhost}
port=${DRIZZLE_PG_PORT:-5432}
user=${DRIZZLE_PG_USER:-drizzle}
cmd=${1:-up}
# Via the environment, not the connection string: no URL escaping, and goose errors cannot echo it.
export PGPASSWORD=${DRIZZLE_PG_PASSWORD:-drizzle}

shopt -s nullglob
ran=0
for dir in services/*/db/migrations sims/*/db/migrations; do
  files=("$dir"/*.sql)
  [ ${#files[@]} -gt 0 ] || continue
  svc=$(basename "$(dirname "$(dirname "$dir")")")
  db=${svc%-api}
  db=${db//-/_}
  echo "migrate: $svc -> database $db ($cmd)"
  goose -dir "$dir" postgres "host='$host' port=$port user='$user' dbname=$db sslmode=disable" "$cmd"
  ran=$((ran + 1))
done
[ "$ran" -gt 0 ] || echo "migrate: no migrations found under services/*/db/migrations or sims/*/db/migrations; nothing to do"
