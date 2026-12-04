#!/bin/sh
# Creates Temporal's two databases if missing and applies their versioned schema; safe to re-run.
set -eu

tool="temporal-sql-tool --plugin postgres12 --ep ${POSTGRES_SEEDS} -u ${POSTGRES_USER} -p ${DB_PORT:-5432}"
for db in temporal:temporal temporal_visibility:visibility; do
  name=${db%%:*}
  dir=${db##*:}
  $tool --db "$name" create-database || echo "database $name exists"
  $tool --db "$name" setup-schema -v 0.0 || echo "schema table exists in $name"
  $tool --db "$name" update-schema -d "/etc/temporal/schema/postgresql/v12/$dir/versioned"
done
