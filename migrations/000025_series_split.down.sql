-- The older version cannot run these steps, so changes still waiting are dropped.
DELETE FROM recurringjob_outbox WHERE step IN ('series_updated', 'series_rule_changed');
ALTER TABLE recurringjob_outbox
    DROP COLUMN claimed_at,
    DROP CONSTRAINT recurringjob_outbox_step_check,
    ADD CONSTRAINT recurringjob_outbox_step_check CHECK (step IN (
        'booking_created', 'series_created', 'series_ended', 'visit_skipped', 'estimate_cancelled', 'invoice_paid',
        'invoice_refunded', 'customer_updated', 'location_updated', 'service_updated'));
ALTER TABLE booking_series DROP COLUMN replaced_rule, DROP COLUMN prior_visits;
