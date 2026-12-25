-- A visit staff moved no longer holds its booked time, so only visits that were not moved are kept from overlapping there.
-- The time a moved visit does hold is checked when a booking is made; staff can move a visit onto a taken time.
ALTER TABLE bookings
    DROP CONSTRAINT bookings_no_overlap,
    ADD CONSTRAINT bookings_no_overlap
        EXCLUDE USING gist (tstzrange(starts_at, ends_at) WITH &&) WHERE (cancelled_at IS NULL AND moved_starts_at IS NULL);

CREATE INDEX bookings_moved_starts_at_idx ON bookings (moved_starts_at) WHERE cancelled_at IS NULL AND moved_starts_at IS NOT NULL;
