-- Portal changes still to be mirrored into RecurringJob_Go. Each row is written in the change's own transaction and
-- deleted once the mirror step succeeds. Rows of one stream run in id order; gate names the stream whose create step
-- must be done first (the booking's or series' job has to exist before a visit of it can be cancelled or paid).
CREATE TABLE recurringjob_outbox (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    step            TEXT        NOT NULL CHECK (step IN ('booking_created', 'series_created', 'series_ended', 'visit_skipped',
                                                         'estimate_cancelled', 'invoice_paid', 'invoice_refunded')),
    local_id        BIGINT      NOT NULL,
    visit_date      DATE, -- the skipped visit's business-local day; only that step has one
    stream          TEXT        NOT NULL,
    gate            TEXT,
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT recurringjob_outbox_visit_date_check CHECK ((step = 'visit_skipped') = (visit_date IS NOT NULL))
);

CREATE INDEX recurringjob_outbox_stream_idx ON recurringjob_outbox (stream, id);
CREATE INDEX recurringjob_outbox_next_attempt_at_idx ON recurringjob_outbox (next_attempt_at);
