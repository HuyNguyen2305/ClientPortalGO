-- Emails still to be sent. Each row is written in the transaction of the change it announces and deleted once it is
-- sent. The address is not stored: it is read from the customer at each try.
CREATE TABLE email_outbox (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    customer_id     BIGINT      NOT NULL REFERENCES customers (id) ON DELETE CASCADE,
    subject         TEXT        NOT NULL,
    body            TEXT        NOT NULL,
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX email_outbox_customer_id_idx ON email_outbox (customer_id);
CREATE INDEX email_outbox_next_attempt_at_idx ON email_outbox (next_attempt_at);
