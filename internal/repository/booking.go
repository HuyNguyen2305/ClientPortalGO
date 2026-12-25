package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"clientportal/internal/model"
)

// Booking SQL lives on BillingDocuments because a booking is written in the same transaction
// as its estimate (created together, cancelled when the estimate is declined).

const bookingSelect = `
SELECT b.id, b.customer_id, b.starts_at, b.ends_at, b.cancelled_at, b.series_id, b.moved_starts_at,
       w.id, w.status, w.started_at, w.completed_at, w.notes,
       s.id, s.name, s.duration_minutes, s.price_cents, s.created_at, s.updated_at,
       l.id, l.customer_id, l.street, l.city, l.state, l.postal_code, l.created_at, l.updated_at,
       d.id, d.number, d.status, d.total_cents
FROM bookings b
JOIN work_orders w ON w.booking_id = b.id
JOIN services s ON s.id = b.service_id
JOIN locations l ON l.id = b.location_id
JOIN billing_documents d ON d.id = b.estimate_id`

func scanBooking(row pgx.Row) (model.Booking, error) {
	var b model.Booking
	var status, work string
	s, l, d := &b.Service, &b.Location, &b.Estimate
	err := row.Scan(&b.ID, &b.CustomerID, &b.StartsAt, &b.EndsAt, &b.CancelledAt, &b.SeriesID, &b.MovedStartsAt,
		&b.WorkOrderID, &work, &b.StartedAt, &b.CompletedAt, &b.Notes,
		&s.ID, &s.Name, &s.DurationMinutes, &s.PriceCents, &s.CreatedAt, &s.UpdatedAt,
		&l.ID, &l.CustomerID, &l.Street, &l.City, &l.State, &l.PostalCode, &l.CreatedAt, &l.UpdatedAt,
		&d.ID, &d.Number, &status, &d.TotalCents)
	d.ParentType, d.Status = model.ParentEstimate, model.Status(status)
	b.Work = model.WorkStatus(work)
	return b, err
}

// AdvanceWork moves a live booking's work order from one status to the next, stamping started_at
// or completed_at. A missing booking is ErrNotFound; one that is cancelled or not in status from
// is ErrConflict. The booking row is locked in the same statement, so a cancel that is running at
// the same time either finishes first (this finds the booking cancelled) or waits for this.
func (r *BillingDocuments) AdvanceWork(ctx context.Context, id int64, from, to model.WorkStatus, notes *string) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	tag, err := r.db.Exec(ctx,
		`WITH b AS (SELECT id FROM bookings WHERE id = $1 AND cancelled_at IS NULL FOR UPDATE)
		 UPDATE work_orders SET status = $3, updated_at = now(),
		        started_at = CASE WHEN $3 = 'in_progress' THEN now() ELSE started_at END,
		        completed_at = CASE WHEN $3 = 'completed' THEN now() ELSE completed_at END,
		        notes = COALESCE($4, notes)
		 WHERE booking_id IN (SELECT id FROM b) AND status = $2`, id, from, to, notes)
	if err != nil {
		return fmt.Errorf("advance work on booking %d: %w", id, mapErr(err))
	}
	if tag.RowsAffected() == 0 {
		var one int
		if err := r.db.QueryRow(ctx, `SELECT 1 FROM bookings WHERE id = $1`, id).Scan(&one); err != nil {
			return fmt.Errorf("advance work on booking %d: %w", id, mapErr(err))
		}
		return fmt.Errorf("%w: booking %d is not %s or is cancelled", model.ErrConflict, id, from)
	}
	return nil
}

// CreateBooking inserts a booking and its work order in one statement. Overlapping a live
// booking is ErrConflict: bookings_no_overlap refuses it for a visit at its booked time, the statement for a moved one.
// A booking that is itself moved is taken as staff placed it.
func (r *BillingDocuments) CreateBooking(ctx context.Context, b model.Booking) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var id int64
	err := r.db.QueryRow(ctx,
		`WITH bk AS (
		     INSERT INTO bookings (customer_id, location_id, service_id, estimate_id, starts_at, ends_at, series_id, moved_starts_at)
		     SELECT $1, $2, $3, $4, $5, $6, $7, $8::timestamptz
		     WHERE $8::timestamptz IS NOT NULL OR NOT EXISTS (
		         SELECT 1 FROM bookings m WHERE m.cancelled_at IS NULL AND m.moved_starts_at IS NOT NULL
		            AND m.moved_starts_at < $6 AND m.moved_starts_at + (m.ends_at - m.starts_at) > $5)
		     RETURNING id, customer_id, service_id)
		 INSERT INTO work_orders (booking_id, customer_id, service_id)
		 SELECT id, customer_id, service_id FROM bk RETURNING booking_id`,
		b.CustomerID, b.Location.ID, b.Service.ID, b.Estimate.ID, b.StartsAt, b.EndsAt, b.SeriesID, b.MovedStartsAt).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("insert booking: %w", errSlotTaken)
	}
	if err != nil {
		return 0, fmt.Errorf("insert booking: %w", mapErr(err))
	}
	return id, nil
}

// CreateSeries inserts the series the jobs of a recurring booking point at; no job is placed
// yet, and generatedThrough is the date before the first one.
func (r *BillingDocuments) CreateSeries(ctx context.Context, customerID, locationID, serviceID int64, firstStart, generatedThrough time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var id int64
	err := r.db.QueryRow(ctx,
		`INSERT INTO booking_series (customer_id, location_id, service_id, first_starts_at, generated_through)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id`, customerID, locationID, serviceID, firstStart, generatedThrough).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert booking series: %w", mapErr(err))
	}
	return id, nil
}

// HasLiveSeries reports whether the customer has a series of the service that has not ended.
func (r *BillingDocuments) HasLiveSeries(ctx context.Context, customerID, serviceID int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var found bool
	if err := r.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM booking_series
		                WHERE customer_id = $1 AND service_id = $2 AND ended_at IS NULL)`, customerID, serviceID).Scan(&found); err != nil {
		return false, fmt.Errorf("check live series: %w", err)
	}
	return found, nil
}

// LockCustomer locks the customer's row until the transaction ends, so two requests of one customer
// cannot both pass a limit check. NO KEY UPDATE leaves the foreign-key inserts of other transactions alone.
func (r *BillingDocuments) LockCustomer(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var one int
	if err := r.db.QueryRow(ctx, `SELECT 1 FROM customers WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&one); err != nil {
		return fmt.Errorf("lock customer %d: %w", id, mapErr(err))
	}
	return nil
}

// CountUpcomingSingles counts the customer's live single bookings (not jobs of a series) that end after now.
func (r *BillingDocuments) CountUpcomingSingles(ctx context.Context, customerID int64, now time.Time) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var n int
	if err := r.db.QueryRow(ctx,
		`SELECT count(*) FROM bookings
		 WHERE customer_id = $1 AND series_id IS NULL AND cancelled_at IS NULL
		   AND COALESCE(moved_starts_at + (ends_at - starts_at), ends_at) > $2`,
		customerID, now).Scan(&n); err != nil {
		return 0, fmt.Errorf("count upcoming bookings: %w", err)
	}
	return n, nil
}

// CountLiveSeries counts the customer's series that have not ended.
func (r *BillingDocuments) CountLiveSeries(ctx context.Context, customerID int64) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var n int
	if err := r.db.QueryRow(ctx,
		`SELECT count(*) FROM booking_series WHERE customer_id = $1 AND ended_at IS NULL`, customerID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count live series: %w", err)
	}
	return n, nil
}

// EndSeries ends the customer's running series so it places no more jobs; a missing, foreign or
// already ended series is ErrNotFound.
func (r *BillingDocuments) EndSeries(ctx context.Context, customerID, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	tag, err := r.db.Exec(ctx,
		`UPDATE booking_series SET ended_at = now() WHERE id = $1 AND customer_id = $2 AND ended_at IS NULL`, id, customerID)
	if err != nil {
		return fmt.Errorf("end series %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("series %d: %w", id, model.ErrNotFound)
	}
	return nil
}

// ListDueSeries returns the ids of running series with dates after their cursor up to `through`, and of those whose
// service was deleted or got a new repeat rule, which are due to end or to be split.
func (r *BillingDocuments) ListDueSeries(ctx context.Context, through time.Time) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	rows, err := r.db.Query(ctx,
		`SELECT id FROM booking_series WHERE ended_at IS NULL
		   AND (generated_through < $1 OR replaced_rule IS NOT NULL OR service_id IN (SELECT id FROM services WHERE status = 'deleted')) ORDER BY id`, through)
	if err != nil {
		return nil, fmt.Errorf("list due series: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("list due series: %w", err)
	}
	return ids, nil
}

// LockSeries returns a running series and locks it until the transaction ends. One another
// instance holds, or one that has ended, is ErrNotFound.
func (r *BillingDocuments) LockSeries(ctx context.Context, id int64) (model.SeriesRun, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var s model.SeriesRun
	err := r.db.QueryRow(ctx,
		`SELECT id, service_id, customer_id, location_id, first_starts_at, generated_through,
		        replaced_rule IS NOT NULL, prior_visits
		 FROM booking_series WHERE id = $1 AND ended_at IS NULL FOR UPDATE SKIP LOCKED`, id).
		Scan(&s.ID, &s.ServiceID, &s.CustomerID, &s.LocationID, &s.FirstStart, &s.GeneratedThrough, &s.RuleChanged, &s.PriorVisits)
	if err != nil {
		return model.SeriesRun{}, fmt.Errorf("lock series %d: %w", id, mapErr(err))
	}
	return s, nil
}

// CountSeriesVisits counts the visits placed for the series, cancelled ones included.
func (r *BillingDocuments) CountSeriesVisits(ctx context.Context, id int64) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var n int
	if err := r.db.QueryRow(ctx, `SELECT count(*) FROM bookings WHERE series_id = $1`, id).Scan(&n); err != nil {
		return 0, fmt.Errorf("count visits of series %d: %w", id, err)
	}
	return n, nil
}

// KeepSeriesRule clears the mark of a changed rule on a series that needs no split.
func (r *BillingDocuments) KeepSeriesRule(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `UPDATE booking_series SET replaced_rule = NULL WHERE id = $1`, id); err != nil {
		return fmt.Errorf("keep rule of series %d: %w", id, err)
	}
	return nil
}

// SplitSeries moves the series' placed visits, with their RecurringJob job and saved steps, to a new series that has
// ended and keeps the old rule, and returns that one's id. The series itself, so its customer's number for it, goes on
// from nextStart with priorVisits behind it. It is ErrConflict while a step of the series may be running: a try is
// far shorter than a minute. Call it inside WithTx after LockSeries.
func (r *BillingDocuments) SplitSeries(ctx context.Context, id int64, nextStart time.Time, priorVisits int) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var old int64
	if err := r.db.QueryRow(ctx,
		`INSERT INTO booking_series (customer_id, location_id, service_id, first_starts_at, generated_through, ended_at, replaced_rule, prior_visits, created_at)
		 SELECT customer_id, location_id, service_id, first_starts_at, generated_through, now(), replaced_rule, prior_visits, created_at
		 FROM booking_series WHERE id = $1 RETURNING id`, id).Scan(&old); err != nil {
		return 0, fmt.Errorf("split series %d: %w", id, mapErr(err))
	}
	// The bookings first: this waits for a cancel in progress, whose step is then there to be moved below.
	if _, err := r.db.Exec(ctx, `UPDATE bookings SET series_id = $2 WHERE series_id = $1`, id, old); err != nil {
		return 0, fmt.Errorf("split series %d: %w", id, mapErr(err))
	}
	var running bool
	if err := r.db.QueryRow(ctx,
		`WITH moved AS (
		     UPDATE recurringjob_outbox SET
		         local_id = CASE WHEN stream = 'series:' || $1::bigint THEN $2 ELSE local_id END,
		         stream = CASE WHEN stream = 'series:' || $1::bigint THEN 'series:' || $2::bigint ELSE stream END,
		         gate = CASE WHEN gate = 'series:' || $1::bigint THEN 'series:' || $2::bigint ELSE gate END
		     WHERE stream = 'series:' || $1::bigint OR gate = 'series:' || $1::bigint RETURNING stream, claimed_at)
		 SELECT EXISTS (SELECT 1 FROM moved WHERE stream = 'series:' || $2::bigint AND claimed_at > now() - interval '1 minute')`,
		id, old).Scan(&running); err != nil {
		return 0, fmt.Errorf("split series %d: %w", id, mapErr(err))
	}
	if running {
		return 0, fmt.Errorf("split series %d: %w: a RecurringJob step is running", id, model.ErrConflict)
	}
	if _, err := r.db.Exec(ctx, `UPDATE recurringjob_links SET local_id = $2 WHERE kind = 'series' AND local_id = $1`, id, old); err != nil {
		return 0, fmt.Errorf("split series %d: %w", id, mapErr(err))
	}
	if _, err := r.db.Exec(ctx, `UPDATE booking_series SET first_starts_at = $2, prior_visits = $3, replaced_rule = NULL WHERE id = $1`,
		id, nextStart, priorVisits); err != nil {
		return 0, fmt.Errorf("split series %d: %w", id, mapErr(err))
	}
	return old, nil
}

// AdvanceSeries moves the series cursor to `through`, and ends the series when done.
func (r *BillingDocuments) AdvanceSeries(ctx context.Context, id int64, through time.Time, done bool) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx,
		`UPDATE booking_series SET generated_through = $2,
		        ended_at = CASE WHEN $3 THEN now() ELSE ended_at END WHERE id = $1`, id, through, done); err != nil {
		return fmt.Errorf("advance series %d: %w", id, err)
	}
	return nil
}

// SeriesJobEstimate returns the customer and estimate of a booking that is a job of a series;
// ok is false for any other booking.
func (r *BillingDocuments) SeriesJobEstimate(ctx context.Context, bookingID int64) (customerID, estimateID int64, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	err = r.db.QueryRow(ctx,
		`SELECT customer_id, estimate_id FROM bookings WHERE id = $1 AND series_id IS NOT NULL`, bookingID).Scan(&customerID, &estimateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("series job of booking %d: %w", bookingID, err)
	}
	return customerID, estimateID, true, nil
}

// CancelBookingForEstimate cancels the live booking that created the estimate and reports whether it did;
// no booking is fine. A booking whose work has started or finished is left alone, so history is never
// rewritten as cancelled.
func (r *BillingDocuments) CancelBookingForEstimate(ctx context.Context, estimateID int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// Lock first, then update in a second statement: that one takes a fresh snapshot, so it sees a Start that
	// committed while this waited for the lock. A booking that is not there is fine.
	if _, err := r.db.Exec(ctx,
		`SELECT 1 FROM bookings WHERE estimate_id = $1 AND cancelled_at IS NULL FOR UPDATE`, estimateID); err != nil {
		return false, fmt.Errorf("lock booking for estimate %d: %w", estimateID, err)
	}
	tag, err := r.db.Exec(ctx,
		`UPDATE bookings SET cancelled_at = now(), updated_at = now()
		 WHERE estimate_id = $1 AND cancelled_at IS NULL
		   AND NOT EXISTS (SELECT 1 FROM work_orders w WHERE w.booking_id = bookings.id AND w.status <> 'scheduled')`,
		estimateID)
	if err != nil {
		return false, fmt.Errorf("cancel booking for estimate %d: %w", estimateID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// WorkStarted reports whether the estimate's live booking has work that is started or finished.
func (r *BillingDocuments) WorkStarted(ctx context.Context, estimateID int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var found bool
	if err := r.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM bookings b JOIN work_orders w ON w.booking_id = b.id
		                WHERE b.estimate_id = $1 AND b.cancelled_at IS NULL AND w.status <> 'scheduled')`,
		estimateID).Scan(&found); err != nil {
		return false, fmt.Errorf("check started work for estimate %d: %w", estimateID, err)
	}
	return found, nil
}

// HasConvertedInvoice reports whether an invoice was created from the estimate; the unique
// index on converted_from_id serves the lookup.
func (r *BillingDocuments) HasConvertedInvoice(ctx context.Context, estimateID int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var found bool
	if err := r.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM billing_documents WHERE converted_from_id = $1)`, estimateID).Scan(&found); err != nil {
		return false, fmt.Errorf("check converted invoice for estimate %d: %w", estimateID, err)
	}
	return found, nil
}

// BusyIntervals returns every live booking overlapping [from, to), whoever booked it, a moved one at its new time.
// The first range test matches bookings_no_overlap, so its GiST index serves the query.
func (r *BillingDocuments) BusyIntervals(ctx context.Context, from, to time.Time) ([]model.Interval, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	rows, err := r.db.Query(ctx,
		`SELECT starts_at, ends_at FROM bookings
		 WHERE cancelled_at IS NULL AND moved_starts_at IS NULL AND tstzrange(starts_at, ends_at) && tstzrange($1, $2)
		 UNION ALL
		 SELECT moved_starts_at, moved_starts_at + (ends_at - starts_at) FROM bookings
		 WHERE cancelled_at IS NULL AND moved_starts_at IS NOT NULL
		   AND moved_starts_at < $2 AND moved_starts_at + (ends_at - starts_at) > $1`, from, to)
	if err != nil {
		return nil, fmt.Errorf("busy intervals: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Interval, error) {
		var iv model.Interval
		err := row.Scan(&iv.Start, &iv.End)
		return iv, err
	})
	if err != nil {
		return nil, fmt.Errorf("busy intervals: %w", err)
	}
	return out, nil
}

// GetBooking returns one of the customer's bookings, cancelled or not.
func (r *BillingDocuments) GetBooking(ctx context.Context, customerID, id int64) (model.Booking, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	b, err := scanBooking(r.db.QueryRow(ctx, bookingSelect+` WHERE b.id = $1 AND b.customer_id = $2`, id, customerID))
	if err != nil {
		return model.Booking{}, fmt.Errorf("get booking %d: %w", id, mapErr(err))
	}
	return b, nil
}

// MoveBooking records the start of a live booking's visit on the day staff moved it to, and returns its customer and
// service name. It is ErrNotFound when the booking was cancelled or already has that start.
func (r *BillingDocuments) MoveBooking(ctx context.Context, id int64, startsAt time.Time) (customerID int64, service string, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if err := r.db.QueryRow(ctx,
		`UPDATE bookings b SET moved_starts_at = $2, updated_at = now() FROM services s
		 WHERE b.id = $1 AND s.id = b.service_id AND b.cancelled_at IS NULL AND b.moved_starts_at IS DISTINCT FROM $2
		 RETURNING b.customer_id, s.name`, id, startsAt).Scan(&customerID, &service); err != nil {
		return 0, "", fmt.Errorf("move booking %d: %w", id, mapErr(err))
	}
	return customerID, service, nil
}

// ClashWith returns the id of another live booking whose visit overlaps the one of booking id, 0 when there is none.
func (r *BillingDocuments) ClashWith(ctx context.Context, id int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var other int64
	if err := r.db.QueryRow(ctx,
		`WITH me AS (SELECT COALESCE(moved_starts_at, starts_at) AS s, ends_at - starts_at AS len FROM bookings WHERE id = $1)
		 SELECT COALESCE(min(b.id), 0) FROM bookings b, me
		 WHERE b.id <> $1 AND b.cancelled_at IS NULL
		   AND COALESCE(b.moved_starts_at, b.starts_at) < me.s + me.len
		   AND COALESCE(b.moved_starts_at, b.starts_at) + (b.ends_at - b.starts_at) > me.s`, id).Scan(&other); err != nil {
		return 0, fmt.Errorf("clash with booking %d: %w", id, err)
	}
	return other, nil
}

// ListWorkOrders returns the customer's work orders newest first, cancelled bookings included, as
// bookings carrying their work order. A "cancelled" status means the booking is cancelled; the
// others exclude cancelled bookings.
func (r *BillingDocuments) ListWorkOrders(ctx context.Context, f model.WorkFilter) ([]model.Booking, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	rows, err := r.db.Query(ctx, bookingSelect+`
		WHERE w.customer_id = $1
		  AND ($2::bigint = 0 OR w.id < $2)
		  AND ($3::bigint = 0 OR w.service_id = $3)
		  AND ($4 = '' OR ($4 = 'cancelled' AND b.cancelled_at IS NOT NULL)
		       OR ($4 <> 'cancelled' AND b.cancelled_at IS NULL AND w.status = $4))
		ORDER BY w.id DESC LIMIT $5`, f.CustomerID, f.AfterID, f.ServiceID, string(f.Status), f.Limit)
	if err != nil {
		return nil, fmt.Errorf("list work orders: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Booking, error) { return scanBooking(row) })
	if err != nil {
		return nil, fmt.Errorf("list work orders: %w", err)
	}
	return out, nil
}

// ListUpcoming returns the customer's live bookings that end after now, soonest first, moved ones by their new day.
func (r *BillingDocuments) ListUpcoming(ctx context.Context, customerID int64, now time.Time) ([]model.Booking, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	rows, err := r.db.Query(ctx, bookingSelect+`
		WHERE b.customer_id = $1 AND b.cancelled_at IS NULL
		  AND COALESCE(b.moved_starts_at + (b.ends_at - b.starts_at), b.ends_at) > $2
		ORDER BY COALESCE(b.moved_starts_at, b.starts_at)`, customerID, now)
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Booking, error) { return scanBooking(row) })
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	return out, nil
}
