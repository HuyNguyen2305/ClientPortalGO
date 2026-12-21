-- A payment can have failed or been refunded; only paid ones count toward an invoice. gateway_ref is the card
-- processor's id for the charge (the PaymentIntent), so a later refund event can find its payment.
ALTER TABLE payments
    ADD COLUMN status      TEXT NOT NULL DEFAULT 'paid',
    ADD COLUMN gateway_ref TEXT,
    ADD CONSTRAINT payments_status_check CHECK (status IN ('paid', 'failed', 'refunded'));

-- A failure is written once per charge, however often the processor reports it.
CREATE UNIQUE INDEX payments_failed_gateway_ref_key ON payments (billing_document_id, gateway_ref)
    WHERE status = 'failed' AND gateway_ref IS NOT NULL;
-- Refund events look a payment up by its charge.
CREATE INDEX payments_gateway_ref_idx ON payments (gateway_ref) WHERE gateway_ref IS NOT NULL;

-- The reporting view shows the status, so a consumer can leave out failed and refunded payments.
CREATE OR REPLACE VIEW reports.payments AS
SELECT p.id, p.billing_document_id AS invoice_id, d.number AS invoice_number, d.customer_id,
       p.amount_cents, p.method, p.card_brand, p.card_last4, p.paid_at, p.status
FROM payments p
JOIN billing_documents d ON d.id = p.billing_document_id;
