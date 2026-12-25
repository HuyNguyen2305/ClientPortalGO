-- Fails while a booking holds the old time of a moved visit: cancel one of the two first.
DROP INDEX IF EXISTS bookings_moved_starts_at_idx;
ALTER TABLE bookings
    DROP CONSTRAINT bookings_no_overlap,
    ADD CONSTRAINT bookings_no_overlap
        EXCLUDE USING gist (tstzrange(starts_at, ends_at) WITH &&) WHERE (cancelled_at IS NULL);
