#!/usr/bin/env bash
# Usage: migrate.sh [goose command, default "up"]
# Runs goose over every services/<name>/db/migrations that holds .sql files, against that service's database.
set -euo pipefail

host=${DRIZZLE_PG_HOST:-localhost}
port=${DRIZZLE_PG_PORT:-5432}
user=${DRIZZLE_PG_USER:-drizzle}
password=${DRIZZLE_PG_PASSWORD:-drizzle}
cmd=${1:-up}

shopt -s nullglob
for dir in services/*/db/migrations; do
  files=("$dir"/*.sql)
  [ ${#files[@]} -gt 0 ] || continue
  svc=$(basename "$(dirname "$(dirname "$dir")")")
  db=${svc%-api}
  db=${db//-/_}
  echo "migrate: $svc -> database $db ($cmd)"
  goose -dir "$dir" postgres "postgres://$user:$password@$host:$port/$db?sslmode=disable" "$cmd"
done
