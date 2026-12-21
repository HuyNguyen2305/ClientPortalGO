-- Failed attempts were never money received. A refunded payment goes back to counting as paid, which is what the
-- invoice's amount_paid_cents (left as the refund set it) no longer says, so a rollback with refunds needs a manual look.
-- A view cannot lose a column in place. The reports_ro grant is repeated, as 000018 does.
DROP VIEW reports.payments;
CREATE VIEW reports.payments AS
SELECT p.id, p.billing_document_id AS invoice_id, d.number AS invoice_number, d.customer_id,
       p.amount_cents, p.method, p.card_brand, p.card_last4, p.paid_at
FROM payments p
JOIN billing_documents d ON d.id = p.billing_document_id;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reports_ro') THEN
        GRANT SELECT ON reports.payments TO reports_ro;
    END IF;
END $$;

DELETE FROM payments WHERE status = 'failed';
DROP INDEX payments_gateway_ref_idx;
DROP INDEX payments_failed_gateway_ref_key;
ALTER TABLE payments
    DROP CONSTRAINT payments_status_check,
    DROP COLUMN gateway_ref,
    DROP COLUMN status;
