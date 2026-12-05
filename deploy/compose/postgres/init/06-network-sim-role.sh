#!/bin/bash
# The role the network-sim service connects as. It is created here, not by the migration, so the migration can
# run as the table owner and grant this role only what the service needs. Runs once, when the data volume
# is first created; the password comes in as DRIZZLE_NETWORK_SIM_PG_PASSWORD.
psql -v ON_ERROR_STOP=1 -v pw="${DRIZZLE_NETWORK_SIM_PG_PASSWORD:-network_sim_app}" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
create role network_sim_app login password :'pw';
SQL
