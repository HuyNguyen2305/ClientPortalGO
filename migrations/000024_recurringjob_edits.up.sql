-- Edits of a customer, location or service that RecurringJob_Go already has a copy of.
ALTER TABLE recurringjob_outbox
    DROP CONSTRAINT recurringjob_outbox_step_check,
    ADD CONSTRAINT recurringjob_outbox_step_check CHECK (step IN (
        'booking_created', 'series_created', 'series_ended', 'visit_skipped', 'estimate_cancelled', 'invoice_paid',
        'invoice_refunded', 'customer_updated', 'location_updated', 'service_updated'));
