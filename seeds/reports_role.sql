-- Creates the read-only role ReportsGO connects as. Plain SQL, so it runs in pgAdmin's Query Tool:
-- open it on the portal's database, replace CHANGE_ME below with a password of 12 or more characters, and run.
-- Do not commit the edited file. Safe to rerun (it also resets the password). The role can read the reports schema only.
DO $$
DECLARE
    pw text := 'CHANGE_ME';
BEGIN
    IF pw = 'CHANGE_ME' OR length(pw) < 12 THEN
        RAISE EXCEPTION 'set a password of 12 or more characters in this script first';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') THEN
        CREATE ROLE reports_ro LOGIN;
    END IF;
    EXECUTE format('ALTER ROLE reports_ro PASSWORD %L', pw);
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO reports_ro', current_database());
END $$;

GRANT USAGE ON SCHEMA reports TO reports_ro;
GRANT SELECT ON ALL TABLES IN SCHEMA reports TO reports_ro;
-- Views added by later migrations are readable without rerunning this file.
ALTER DEFAULT PRIVILEGES IN SCHEMA reports GRANT SELECT ON TABLES TO reports_ro;
