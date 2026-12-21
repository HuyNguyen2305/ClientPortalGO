-- Maps portal rows to their RecurringJob_Go counterparts (uuid ids live in another database).
CREATE TABLE recurringjob_links (
    kind       TEXT        NOT NULL CHECK (kind IN ('customer', 'location', 'service', 'booking', 'series')),
    local_id   BIGINT      NOT NULL,
    remote_id  UUID        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, local_id)
);
