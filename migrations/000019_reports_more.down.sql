DROP INDEX bookings_starts_at_idx;
DROP INDEX payments_paid_at_idx;
DROP VIEW reports.booking_series;
DROP VIEW reports.services;
DROP VIEW reports.locations;
-- CREATE OR REPLACE cannot drop columns, so recreate the view as 000018 made it.
DROP VIEW reports.customers;
CREATE VIEW reports.customers AS
SELECT c.id, c.account_number, c.name, c.created_at,
       (SELECT count(*) FROM locations l WHERE l.customer_id = c.id) AS location_count
FROM customers c;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') THEN
        GRANT SELECT ON reports.customers TO reports_ro;
    END IF;
END $$;
