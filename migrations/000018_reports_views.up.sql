-- Stable read-only shapes for ReportsGO, which reads this database. Customer email and phone are left out on purpose.
-- shortcut: plain views, fine until a report scans millions of rows; make them materialized or add indexes then.
CREATE SCHEMA reports;

CREATE VIEW reports.customers AS
SELECT c.id, c.account_number, c.name, c.created_at,
       (SELECT count(*) FROM locations l WHERE l.customer_id = c.id) AS location_count
FROM customers c;

CREATE VIEW reports.billing_documents AS
SELECT id, parent_type, number, customer_id, location_id, status, document_date, total_cents,
       amount_paid_cents, total_cents - amount_paid_cents AS balance_due_cents, converted_from_id, created_at
FROM billing_documents;

CREATE VIEW reports.payments AS
SELECT p.id, p.billing_document_id AS invoice_id, d.number AS invoice_number, d.customer_id,
       p.amount_cents, p.method, p.card_brand, p.card_last4, p.paid_at
FROM payments p
JOIN billing_documents d ON d.id = p.billing_document_id;

-- status is "cancelled" for a cancelled booking, else the work order's own status.
CREATE VIEW reports.work_orders AS
SELECT w.id, w.booking_id, w.customer_id, w.service_id, s.name AS service_name, b.location_id, b.series_id,
       b.estimate_id,
       CASE WHEN b.cancelled_at IS NOT NULL THEN 'cancelled' ELSE w.status END AS status,
       b.starts_at, b.ends_at, w.started_at, w.completed_at, b.cancelled_at
FROM work_orders w
JOIN bookings b ON b.id = w.booking_id
JOIN services s ON s.id = w.service_id;

-- The role is created by hand (it needs a password, which does not belong in git); with it in place, rerun this grant.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') THEN
        GRANT USAGE ON SCHEMA reports TO reports_ro;
        GRANT SELECT ON ALL TABLES IN SCHEMA reports TO reports_ro;
    END IF;
END $$;
