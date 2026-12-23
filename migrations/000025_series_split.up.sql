-- A service's new repeat rule splits its running series: the placed visits move to an ended series that keeps the old
-- rule, and the series goes on from its next visit under the new one.
ALTER TABLE booking_series
    -- The rule the series was following when its service's repeat rule changed; on a running series the split is still
    -- to be made, on an ended one it is the rule its visits had.
    ADD COLUMN replaced_rule JSONB,
    -- Visits placed before the split, which count toward "ends after N visits".
    ADD COLUMN prior_visits  INT NOT NULL DEFAULT 0 CHECK (prior_visits >= 0);

ALTER TABLE recurringjob_outbox
    ADD COLUMN claimed_at TIMESTAMPTZ, -- the last try's start
    DROP CONSTRAINT recurringjob_outbox_step_check,
    ADD CONSTRAINT recurringjob_outbox_step_check CHECK (step IN (
        'booking_created', 'series_created', 'series_updated', 'series_rule_changed', 'series_ended', 'visit_skipped',
        'estimate_cancelled', 'invoice_paid', 'invoice_refunded', 'customer_updated', 'location_updated', 'service_updated'));
