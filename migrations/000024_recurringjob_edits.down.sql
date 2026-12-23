-- The older version cannot run these steps, so edits still waiting are dropped.
DELETE FROM recurringjob_outbox WHERE step IN ('customer_updated', 'location_updated', 'service_updated');
ALTER TABLE recurringjob_outbox
    DROP CONSTRAINT recurringjob_outbox_step_check,
    ADD CONSTRAINT recurringjob_outbox_step_check CHECK (step IN (
        'booking_created', 'series_created', 'series_ended', 'visit_skipped', 'estimate_cancelled', 'invoice_paid',
        'invoice_refunded'));
