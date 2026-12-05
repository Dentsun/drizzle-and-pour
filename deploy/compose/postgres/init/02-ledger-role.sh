#!/bin/bash
# The role the ledger service connects as. It is created here, not by the migration, so the migration can
# run as the table owner and grant this role less than ownership (INV-3). Runs once, when the data volume
# is first created; the password comes in as DRIZZLE_LEDGER_PG_PASSWORD.
psql -v ON_ERROR_STOP=1 -v pw="${DRIZZLE_LEDGER_PG_PASSWORD:-ledger_app}" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
create role ledger_app login password :'pw';
SQL
