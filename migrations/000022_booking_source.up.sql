-- Where a booking came from. The portal's own booking endpoints leave the default; a booking made some other way
-- (staff, an import) sets 'staff'. ReportsGO reads it as "booked online".
ALTER TABLE bookings ADD COLUMN source TEXT NOT NULL DEFAULT 'online',
    ADD CONSTRAINT bookings_source_check CHECK (source IN ('online', 'staff'));
