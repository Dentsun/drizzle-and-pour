#!/bin/bash
# The role the card-auth service connects as. It is created here, not by the migration, so the migration can
# run as the table owner and grant this role only what the service needs. Runs once, when the data volume
# is first created; the password comes in as DRIZZLE_CARD_AUTH_PG_PASSWORD.
psql -v ON_ERROR_STOP=1 -v pw="${DRIZZLE_CARD_AUTH_PG_PASSWORD:-card_auth_app}" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
create role card_auth_app login password :'pw';
SQL
