#!/bin/sh
set -eu

# The stock schema setup uses the persistence login for both databases.
# Run the same versioned migrations with separate owners before server startup.
migrate() {
    export SQL_PASSWORD="$2"
    schema="/etc/temporal/schema/postgresql/v12/$3/versioned"
    set -- temporal-sql-tool --plugin "$DB" --ep "$POSTGRES_SEEDS" -p "$DB_PORT" -u "$1" --db "$1"
    "$@" setup-schema -v 0.0
    "$@" update-schema -d "$schema"
}
migrate "$POSTGRES_USER" "$POSTGRES_PWD" temporal
migrate "$VISIBILITY_POSTGRES_USER" "$VISIBILITY_POSTGRES_PWD" visibility
unset SQL_PASSWORD
exec /etc/temporal/entrypoint.sh autosetup
