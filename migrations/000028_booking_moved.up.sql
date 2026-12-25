-- When staff moved the visit in RecurringJob: its start on the new day. starts_at stays as booked, because the visit is
-- matched to RecurringJob by the booked day. Empty for a visit that was not moved.
ALTER TABLE bookings ADD COLUMN moved_starts_at TIMESTAMPTZ;
