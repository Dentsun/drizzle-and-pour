#!/bin/bash
# The role the accounts-api service connects as. It is created here, not by the migration, so the migration can
# run as the table owner and grant this role only what the service needs. Runs once, when the data volume
# is first created; the password comes in as DRIZZLE_ACCOUNTS_PG_PASSWORD.
psql -v ON_ERROR_STOP=1 -v pw="${DRIZZLE_ACCOUNTS_PG_PASSWORD:-accounts_app}" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
create role accounts_app login password :'pw';
SQL
