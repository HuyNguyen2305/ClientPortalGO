-- More report views for ReportsGO, contact details on customers, and date indexes for range queries.
-- Anyone holding reports_ro can now read customer email and phone.
CREATE OR REPLACE VIEW reports.customers AS
SELECT c.id, c.account_number, c.name, c.created_at,
       (SELECT count(*) FROM locations l WHERE l.customer_id = c.id) AS location_count,
       c.email, c.phone
FROM customers c;

CREATE VIEW reports.locations AS
SELECT id, customer_id, street, city, state, postal_code, created_at
FROM locations;

CREATE VIEW reports.services AS
SELECT id, name, duration_minutes, price_cents, status, color, repeat_unit, repeat_every, repeat_by,
       ends_kind, ends_after, ends_on, created_at
FROM services;

CREATE VIEW reports.booking_series AS
SELECT id, customer_id, location_id, service_id, first_starts_at, generated_through, ended_at, created_at,
       CASE WHEN ended_at IS NULL THEN 'active' ELSE 'ended' END AS status
FROM booking_series;

-- shortcut: no billing_documents (document_date) index, because the existing list index starts with customer_id;
-- add one if a report filters on the date across all customers and gets slow.
CREATE INDEX payments_paid_at_idx ON payments (paid_at);
CREATE INDEX bookings_starts_at_idx ON bookings (starts_at);

-- A grant made earlier does not cover views created since.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') THEN
        GRANT SELECT ON ALL TABLES IN SCHEMA reports TO reports_ro;
    END IF;
END $$;
