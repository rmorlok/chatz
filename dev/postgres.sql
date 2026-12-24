-- Runs under psql on every bootstrap. Never reset a provisioned password.
\getenv runtime CHATZ_DB_PASSWORD
\getenv migrate CHATZ_MIGRATE_PASSWORD
\getenv operator CHATZ_OPERATOR_PASSWORD
\getenv persistence POSTGRES_PWD
\getenv visibility VISIBILITY_POSTGRES_PWD

SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', login, secret)
FROM (VALUES
    ('chatz', :'runtime'),
    ('chatz_migrate', :'migrate'),
    ('chatz_operator', :'operator'),
    ('temporal', :'persistence'),
    ('temporal_visibility', :'visibility')
) AS credentials(login, secret)
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = login)
\gexec

SELECT format('CREATE DATABASE %I OWNER %I', db, db_owner)
FROM (VALUES
    ('chatz', 'chatz_migrate'),
    ('temporal', 'temporal'),
    ('temporal_visibility', 'temporal_visibility')
) AS databases(db, db_owner)
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = db)
\gexec

REVOKE ALL ON DATABASE chatz, temporal, temporal_visibility FROM PUBLIC;
GRANT CONNECT ON DATABASE chatz TO chatz, chatz_operator;
\connect chatz
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO chatz, chatz_operator;
ALTER DEFAULT PRIVILEGES FOR ROLE chatz_migrate IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO chatz;
ALTER DEFAULT PRIVILEGES FOR ROLE chatz_migrate IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO chatz;

-- Version metadata belongs to the migrator. The runtime may only read it.
CREATE SCHEMA IF NOT EXISTS chatz_migrations AUTHORIZATION chatz_migrate;
GRANT USAGE ON SCHEMA chatz_migrations TO chatz, chatz_operator;
ALTER DEFAULT PRIVILEGES FOR ROLE chatz_migrate IN SCHEMA chatz_migrations
    GRANT SELECT ON TABLES TO chatz;

-- Upgrade existing volumes. On fresh databases the account migration grants
-- this after the migration runner creates the version table.
SELECT 'GRANT SELECT ON chatz_migrations.schema_migrations TO chatz_operator'
WHERE to_regclass('chatz_migrations.schema_migrations') IS NOT NULL
\gexec
