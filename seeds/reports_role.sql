-- Creates the read-only role ReportsGO connects as. Run once per database as an admin; safe to rerun (it also resets the password):
--   psql "$DATABASE_URL" -v pw='a-long-random-password' -f seeds/reports_role.sql
-- The role can read the reports schema and nothing else.
SELECT 'CREATE ROLE reports_ro LOGIN' WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') \gexec
SELECT format('ALTER ROLE reports_ro PASSWORD %L', :'pw') \gexec
SELECT format('GRANT CONNECT ON DATABASE %I TO reports_ro', current_database()) \gexec
GRANT USAGE ON SCHEMA reports TO reports_ro;
GRANT SELECT ON ALL TABLES IN SCHEMA reports TO reports_ro;
-- Views added by later migrations are readable without rerunning this file.
ALTER DEFAULT PRIVILEGES IN SCHEMA reports GRANT SELECT ON TABLES TO reports_ro;
