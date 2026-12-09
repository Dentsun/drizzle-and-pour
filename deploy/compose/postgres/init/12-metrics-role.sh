#!/bin/bash
# The login recon reads the replication slots' lag with. pg_monitor and nothing else: it can read the statistics views
# and pg_replication_slots, but no table and no slot control. Runs once, when the data volume is first created; the
# password comes in as DRIZZLE_RECON_METRICS_PG_PASSWORD.
psql -v ON_ERROR_STOP=1 -v pw="${DRIZZLE_RECON_METRICS_PG_PASSWORD:-drizzle_metrics}" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
create role drizzle_metrics login password :'pw';
grant pg_monitor to drizzle_metrics;
SQL
