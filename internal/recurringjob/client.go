// Package recurringjob mirrors portal bookings into one RecurringJob_Go tenant schema by writing its tables
// directly. The two databases cannot share a transaction, so every call is a separate, idempotent step. Its SQL is
// a deliberate exception to "SQL lives in internal/repository": it writes another service's schema.
package recurringjob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"clientportal/internal/model"
	"clientportal/internal/repository/db"
)

// Link kinds stored in recurringjob_links.
const (
	kindCustomer = "customer"
	kindLocation = "location"
	kindService  = "service"
	kindBooking  = "booking"
	kindSeries   = "series"
)

// Client writes to the RecurringJob_Go tenant schema its pool is pinned to; portal holds the link table and the
// portal rows being mirrored.
type Client struct {
	rj     db.DBTX
	begin  func(context.Context) (pgx.Tx, error)
	portal db.DBTX
	loc    *time.Location // the business timezone: RecurringJob stores a job's date and time as local civil values
	// timeout bounds each public call, so a slow or locked RecurringJob database cannot hold a request open.
	timeout time.Duration
	// api and schema reach RecurringJob_Go over HTTP; an empty api leaves StaffVisits off.
	api, schema, apiKey string
	// holding lets one HoldSchedule at a time have a connection, so waiting bookings cannot use up the pool.
	holding chan struct{}
}

// New returns a client over the RecurringJob pool (from Dial) and the portal database; each call gets timeout.
func New(rj *pgxpool.Pool, portal db.DBTX, loc *time.Location, timeout time.Duration) *Client {
	return &Client{rj: rj, begin: rj.Begin, portal: portal, loc: loc, timeout: timeout, holding: make(chan struct{}, 1)}
}

// Dial opens a pool whose search_path is the tenant schema alone, so the client's unqualified table names resolve
// there or fail; with public on the path a wrong schema would write to the portal's own tables of the same name.
// schema must already be validated (config does it).
func Dial(ctx context.Context, url, schema string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("recurringjob: %w", err)
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("recurringjob: %w", err)
	}
	return pool, nil
}

func (c *Client) remote(ctx context.Context, kind string, id int64) (string, bool, error) {
	var r string
	err := c.portal.QueryRow(ctx, `SELECT remote_id::text FROM recurringjob_links WHERE kind = $1 AND local_id = $2`, kind, id).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("recurringjob link %s %d: %w", kind, id, err)
	}
	return r, true, nil
}

// ensure returns the RecurringJob id linked to a portal row, creating the row on first use. The link is saved first,
// with a new id, and create inserts the row under that id unless it exists; so a retry after a lost answer, or two
// first uses at once, end up with one row.
func (c *Client) ensure(ctx context.Context, kind string, id int64, create func(remoteID string) error) (string, error) {
	var r string
	// The no-op UPDATE makes RETURNING give the existing row's id when the link is already there.
	if err := c.portal.QueryRow(ctx, `INSERT INTO recurringjob_links (kind, local_id, remote_id) VALUES ($1, $2, gen_random_uuid())
		ON CONFLICT (kind, local_id) DO UPDATE SET kind = EXCLUDED.kind RETURNING remote_id::text`, kind, id).Scan(&r); err != nil {
		return "", fmt.Errorf("recurringjob link %s %d: %w", kind, id, err)
	}
	if err := create(r); err != nil {
		return "", fmt.Errorf("recurringjob %s %d: %w", kind, id, err)
	}
	return r, nil
}

// customer, location and serviceType copy the portal row once, at first use; edits after that are sent by
// CustomerUpdated, LocationUpdated and ServiceUpdated.
func (c *Client) customer(ctx context.Context, id int64) (string, error) {
	return c.ensure(ctx, kindCustomer, id, func(r string) error {
		var name string
		var email, phone *string
		if err := c.portal.QueryRow(ctx, `SELECT name, email, phone FROM customers WHERE id = $1`, id).Scan(&name, &email, &phone); err != nil {
			return err
		}
		_, err := c.rj.Exec(ctx, `INSERT INTO customers (id, name, email, phone) VALUES ($1, $2, $3, $4) ON CONFLICT (id) DO NOTHING`, r, name, email, phone)
		return err
	})
}

func (c *Client) location(ctx context.Context, id int64) (string, error) {
	return c.ensure(ctx, kindLocation, id, func(r string) error {
		var customerID int64
		var street, city, state, zip string
		if err := c.portal.QueryRow(ctx, `SELECT customer_id, street, city, state, postal_code FROM locations WHERE id = $1`, id).
			Scan(&customerID, &street, &city, &state, &zip); err != nil {
			return err
		}
		cust, err := c.customer(ctx, customerID)
		if err != nil {
			return err
		}
		_, err = c.rj.Exec(ctx, `INSERT INTO locations (id, customer_id, address_line1, city, state, zip) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING`, r, cust, street, city, state, zip)
		return err
	})
}

func (c *Client) serviceType(ctx context.Context, svc model.Service) (string, error) {
	return c.ensure(ctx, kindService, svc.ID, func(r string) error {
		_, err := c.rj.Exec(ctx, `INSERT INTO service_types (id, name) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, r, svc.Name)
		return err
	})
}

// job inserts an unconfirmed job with the given id for the first visit at start; rule is nil for a single visit.
func (c *Client) job(ctx context.Context, id string, customerID, locationID int64, svc model.Service, start time.Time, rule []byte) error {
	cust, err := c.customer(ctx, customerID)
	if err != nil {
		return err
	}
	loc, err := c.location(ctx, locationID)
	if err != nil {
		return err
	}
	st, err := c.serviceType(ctx, svc)
	if err != nil {
		return err
	}
	local := start.In(c.loc)
	_, err = c.rj.Exec(ctx, `INSERT INTO jobs (id, customer_id, location_id, service_type_id, date, start_time, length_minutes, status, recurrence)
		VALUES ($1, $2, $3, $4, $5::date, $6::time, $7, 'unconfirmed', $8) ON CONFLICT (id) DO NOTHING`,
		id, cust, loc, st, local.Format(time.DateOnly), local.Format(time.TimeOnly), svc.DurationMinutes, rule)
	return err
}

// BookingCreated gives a single booking its own job.
func (c *Client) BookingCreated(ctx context.Context, bookingID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var customerID, locationID int64
	var svc model.Service
	var start time.Time
	if err := c.portal.QueryRow(ctx, `SELECT b.customer_id, b.location_id, b.starts_at, s.id, s.name,
			(extract(epoch FROM b.ends_at - b.starts_at) / 60)::int
		FROM bookings b JOIN services s ON s.id = b.service_id WHERE b.id = $1`, bookingID).
		Scan(&customerID, &locationID, &start, &svc.ID, &svc.Name, &svc.DurationMinutes); err != nil {
		return fmt.Errorf("recurringjob booking %d: %w", bookingID, err)
	}
	_, err := c.ensure(ctx, kindBooking, bookingID, func(r string) error {
		return c.job(ctx, r, customerID, locationID, svc, start, nil)
	})
	return err
}

// CheckSeries reports whether a series of svc starting at first has a RecurringJob rule that repeats it exactly.
func (c *Client) CheckSeries(svc model.Service, first time.Time) error {
	_, err := RuleJSON(svc.Recurrence, first.In(c.loc))
	return err
}

// loadedSeries is what a series' RecurringJob job is made of.
type loadedSeries struct {
	customerID, locationID int64
	svc                    model.Service
	first                  time.Time
	rule                   []byte
}

// series reads a portal series with the rule it follows: its service's current one, or the one it had before a change
// that has split it or is about to. Visits from before a split come off an "ends after N" rule. The rule never ends
// before the dates already placed, which RecurringJob would otherwise drop from its history.
func (c *Client) series(ctx context.Context, id int64) (loadedSeries, error) {
	var l loadedSeries
	var prior int
	var through time.Time
	r := &l.svc.Recurrence
	if err := c.portal.QueryRow(ctx, `SELECT bs.customer_id, bs.location_id, bs.first_starts_at, bs.generated_through, bs.prior_visits,
			s.id, s.name, r.minutes, r.unit, r.every, COALESCE(r.by, ''), r.ends_kind, COALESCE(r.ends_after, 0), r.ends_on
		FROM booking_series bs JOIN services s ON s.id = bs.service_id,
			jsonb_to_record(COALESCE(bs.replaced_rule, jsonb_build_object('unit', s.repeat_unit, 'every', s.repeat_every,
				'by', s.repeat_by, 'ends_kind', s.ends_kind, 'ends_after', s.ends_after, 'ends_on', s.ends_on, 'minutes', s.duration_minutes)))
			AS r(unit text, every int, by text, ends_kind text, ends_after int, ends_on date, minutes int)
		WHERE bs.id = $1`, id).
		Scan(&l.customerID, &l.locationID, &l.first, &through, &prior, &l.svc.ID, &l.svc.Name, &l.svc.DurationMinutes,
			&r.Unit, &r.Every, &r.By, &r.EndsKind, &r.EndsAfter, &r.EndsOn); err != nil {
		return l, fmt.Errorf("recurringjob series %d: %w", id, err)
	}
	local := l.first.In(c.loc)
	if r.EndsKind != model.EndsNever {
		endless := *r
		endless.EndsKind = model.EndsNever
		y, m, d := local.Date()
		placed := endless.Days(time.Date(y, m, d, 0, 0, 0, 0, time.UTC), through)
		r.EndsAfter = max(r.EndsAfter-prior, len(placed), 1)
		if r.EndsOn != nil && len(placed) > 0 && r.EndsOn.Before(placed[len(placed)-1]) {
			r.EndsOn = &placed[len(placed)-1]
		}
	}
	var err error
	l.rule, err = RuleJSON(*r, local)
	return l, err
}

// SeriesCreated gives a recurring series one job whose recurrence repeats it; the series' bookings are that job's
// visits, so they get no job of their own.
func (c *Client) SeriesCreated(ctx context.Context, seriesID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	l, err := c.series(ctx, seriesID)
	if err != nil {
		return err
	}
	_, err = c.ensure(ctx, kindSeries, seriesID, func(id string) error {
		return c.job(ctx, id, l.customerID, l.locationID, l.svc, l.first, l.rule)
	})
	return err
}

// SeriesUpdated gives the series' job its service's current end and length. The job keeps its own repeat, which can
// differ from the service's when that changed before series were split.
func (c *Client) SeriesUpdated(ctx context.Context, seriesID int64) error {
	return c.updateSeries(ctx, seriesID, `UPDATE jobs SET length_minutes = $3, updated_at = now(),
		recurrence = (recurrence - '{endsType,endsAfterCount,endsOnDate}'::text[]) || (SELECT jsonb_object_agg(key, value)
			FROM jsonb_each($2::jsonb) WHERE key IN ('endsType', 'endsAfterCount', 'endsOnDate'))
		WHERE id = $1 AND recurrence IS NOT NULL`)
}

// SeriesRuleChanged gives the series' job its service's current repeat, end and length. It is for a series with no
// visit placed: RecurringJob works out past visits from the rule too, so one that has begun is split instead.
func (c *Client) SeriesRuleChanged(ctx context.Context, seriesID int64) error {
	return c.updateSeries(ctx, seriesID, `UPDATE jobs SET length_minutes = $3, updated_at = now(), recurrence = $2
		WHERE id = $1 AND recurrence IS NOT NULL`)
}

// updateSeries runs update on the series' job with the rule ($2) and length ($3) the series follows.
func (c *Client) updateSeries(ctx context.Context, seriesID int64, update string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, ok, err := c.remote(ctx, kindSeries, seriesID)
	if err != nil || !ok {
		return err
	}
	l, err := c.series(ctx, seriesID)
	if err != nil {
		return err
	}
	if _, err := c.rj.Exec(ctx, update, job, l.rule, l.svc.DurationMinutes); err != nil {
		return fmt.Errorf("recurringjob series %d update: %w", seriesID, err)
	}
	return nil
}

// SeriesEnded stops the series' job from repeating past the day the series ended, or past its last live booking when
// the portal already placed jobs further out (ending a series keeps those). The rule cannot end before the first visit,
// so a series that ends earlier has that visit cancelled. A later visit that staff already moved is stored apart from the
// rule, so it is cancelled too. A series that never reached RecurringJob is ignored.
func (c *Client) SeriesEnded(ctx context.Context, seriesID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, ok, err := c.remote(ctx, kindSeries, seriesID)
	if err != nil || !ok {
		return err
	}
	var end time.Time
	if err := c.portal.QueryRow(ctx, `SELECT greatest(s.ended_at,
			(SELECT max(starts_at) FROM bookings WHERE series_id = s.id AND cancelled_at IS NULL))
		FROM booking_series s WHERE s.id = $1`, seriesID).Scan(&end); err != nil {
		return fmt.Errorf("recurringjob end series %d: %w", seriesID, err)
	}
	last := end.In(c.loc).Format(time.DateOnly)
	var first string
	var early bool // the series ended before its first visit
	err = c.rj.QueryRow(ctx, `UPDATE jobs SET updated_at = now(),
		recurrence = (recurrence - 'endsAfterCount') || jsonb_build_object('endsType', 'on_date', 'endsOnDate', to_char(greatest($2::date, date), 'YYYY-MM-DD'))
		WHERE id = $1 AND recurrence IS NOT NULL RETURNING date::text, date > $2::date`, job, last).Scan(&first, &early)
	if errors.Is(err, pgx.ErrNoRows) { // staff removed the job or its rule: nothing repeats
		return nil
	}
	if err != nil {
		return fmt.Errorf("recurringjob end series %d: %w", seriesID, err)
	}
	if early {
		if err := c.cancelVisit(ctx, job, first, true); err != nil {
			return err
		}
	}
	// Each move is followed from the day the rule gave the visit, because only that day tells whether it is past the end.
	rows, err := c.rj.Query(ctx, `WITH RECURSIVE moves(day) AS (
			SELECT rescheduled_to FROM job_occurrences
			WHERE job_id = $1 AND status = 'rescheduled' AND rescheduled_from IS NULL AND occurrence_date > $2::date
			UNION ALL
			SELECT o.rescheduled_to FROM moves JOIN job_occurrences o
				ON o.job_id = $1 AND o.occurrence_date = moves.day AND o.status = 'rescheduled')
		SELECT o.occurrence_date::text FROM moves JOIN job_occurrences o ON o.job_id = $1 AND o.occurrence_date = moves.day
		WHERE o.status IN ('unconfirmed', 'confirmed')`, job, last)
	if err != nil {
		return fmt.Errorf("recurringjob end series %d: moved visits: %w", seriesID, err)
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("recurringjob end series %d: moved visits: %w", seriesID, err)
	}
	for _, day := range days {
		if err := c.cancelVisit(ctx, job, day, true); err != nil {
			return err
		}
	}
	return nil
}

// VisitSkipped cancels the series' visit on day, a calendar date, because the portal found its time taken and did not
// book it. The rest of the series repeats on. A series that never reached RecurringJob is ignored, and so is a visit
// staff have already moved: its new day does not have the taken time.
func (c *Client) VisitSkipped(ctx context.Context, seriesID int64, day time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, ok, err := c.remote(ctx, kindSeries, seriesID)
	if err != nil || !ok {
		return err
	}
	return c.cancelVisit(ctx, job, day.Format(time.DateOnly), false)
}

// visitFrom reads the linked job and start of booking b. It is one statement, so a series split in between cannot give
// the booking the other half's job.
const visitFrom = `SELECT l.remote_id::text, b.starts_at FROM bookings b JOIN recurringjob_links l
	ON l.kind = CASE WHEN b.series_id IS NULL THEN 'booking' ELSE 'series' END AND l.local_id = COALESCE(b.series_id, b.id) `

// visitOf finds the RecurringJob job and the visit date a portal booking maps to; where narrows visitFrom to it.
// ok is false when the booking never reached RecurringJob.
func (c *Client) visitOf(ctx context.Context, where string, id int64) (job, date string, ok bool, err error) {
	var start time.Time
	if err = c.portal.QueryRow(ctx, visitFrom+where, id).Scan(&job, &start); errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	} else if err != nil {
		return "", "", false, fmt.Errorf("recurringjob visit: %w", err)
	}
	return job, start.In(c.loc).Format(time.DateOnly), true, nil
}

// visitDays is a WITH clause listing in days every day job $1's visit booked for $2 has been on. When staff move a visit,
// RecurringJob marks the old day rescheduled and opens the new one; unpaid invoices follow it and paid ones stay behind.
const visitDays = `WITH RECURSIVE days(day) AS (
	SELECT $2::date
	UNION ALL
	SELECT o.rescheduled_to FROM days JOIN job_occurrences o
		ON o.job_id = $1 AND o.occurrence_date = days.day AND o.status = 'rescheduled') `

// EstimateCancelled cancels the visit of a booking whose estimate was declined or cancelled.
func (c *Client) EstimateCancelled(ctx context.Context, estimateID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `WHERE b.estimate_id = $1`, estimateID)
	if err != nil || !ok {
		return err
	}
	return c.cancelVisit(ctx, job, date, true)
}

// cancelVisit cancels a job's visit on date: its occurrence, the unpaid invoices and the unfinished work orders of
// that visit, under the occurrence lock RecurringJob uses. With follow, a visit staff moved is cancelled on its new day.
func (c *Client) cancelVisit(ctx context.Context, job, date string, follow bool) error {
	tx, err := c.begin(ctx)
	if err != nil {
		return fmt.Errorf("recurringjob cancel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':' || $1::text || ':' || $2::text, 0))`, job, date); err != nil {
			return fmt.Errorf("recurringjob cancel: %w", err)
		}
		if !follow {
			break
		}
		// Read under the day's lock, which a move holds too; a move is always to a later day, so this ends.
		var to string
		err := tx.QueryRow(ctx, `SELECT rescheduled_to::text FROM job_occurrences
			WHERE job_id = $1 AND occurrence_date = $2::date AND status = 'rescheduled'`, job, date).Scan(&to)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return fmt.Errorf("recurringjob cancel: %w", err)
		}
		date = to
	}
	for _, q := range []string{
		// A completed visit stays completed: the WHERE leaves it alone.
		`INSERT INTO job_occurrences (job_id, occurrence_date, status) VALUES ($1, $2::date, 'canceled')
			ON CONFLICT (job_id, occurrence_date) DO UPDATE SET status = 'canceled', updated_at = now()
			WHERE job_occurrences.status IN ('unconfirmed', 'confirmed')`,
		`UPDATE customer_documents SET status = 'void', updated_at = now()
			WHERE type = 'invoice' AND job_id = $1 AND occurrence_date = $2::date AND status IN ('draft', 'sent')`,
		`UPDATE work_orders SET status = 'canceled', updated_at = now()
			WHERE job_id = $1 AND occurrence_date = $2::date AND status IN ('draft', 'scheduled', 'in_progress')`,
	} {
		if _, err := tx.Exec(ctx, q, job, date); err != nil {
			return fmt.Errorf("recurringjob cancel: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// InvoicePaid marks the RecurringJob invoice of a fully paid portal invoice paid. While RecurringJob has no sent
// invoice for that visit (not created yet, or still a draft) it is model.ErrSyncWaiting: RecurringJob numbers an invoice
// when it is sent, so a draft cannot jump to paid. A portal invoice that is no longer paid, because it was refunded
// meanwhile, is left alone.
func (c *Client) InvoicePaid(ctx context.Context, invoiceID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `JOIN billing_documents d ON d.converted_from_id = b.estimate_id WHERE d.id = $1 AND d.status = 'paid'`, invoiceID)
	if err != nil || !ok {
		return err
	}
	tag, err := c.rj.Exec(ctx, visitDays+`UPDATE customer_documents SET status = 'paid', paid_at = now(), updated_at = now()
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date IN (SELECT day FROM days) AND status = 'sent'`, job, date)
	if err != nil {
		return fmt.Errorf("recurringjob invoice paid: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// Nothing was sent. A retry on an invoice already marked paid is fine.
	var paid bool
	if err := c.rj.QueryRow(ctx, visitDays+`SELECT EXISTS (SELECT 1 FROM customer_documents
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date IN (SELECT day FROM days) AND status = 'paid')`, job, date).Scan(&paid); err != nil {
		return fmt.Errorf("recurringjob invoice paid: %w", err)
	}
	if !paid {
		return fmt.Errorf("recurringjob job %s on %s: %w", job, date, model.ErrSyncWaiting)
	}
	return nil
}

// InvoiceRefunded marks the RecurringJob invoice of a portal invoice whose money all went back refunded, which also
// frees the visit for a new invoice. It does nothing to an invoice that is not paid: one still sent or in draft was
// never paid there, and a refunded one is a repeat. A portal invoice paid again since the refund stays paid.
func (c *Client) InvoiceRefunded(ctx context.Context, invoiceID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `JOIN billing_documents d ON d.converted_from_id = b.estimate_id WHERE d.id = $1 AND d.status <> 'paid'`, invoiceID)
	if err != nil || !ok {
		return err
	}
	tag, err := c.rj.Exec(ctx, visitDays+`UPDATE customer_documents SET status = 'refunded', refunded_at = now(), updated_at = now()
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date IN (SELECT day FROM days) AND status = 'paid'`, job, date)
	if err != nil {
		return fmt.Errorf("recurringjob invoice refunded: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var refunded bool
	if err := c.rj.QueryRow(ctx, visitDays+`SELECT EXISTS (SELECT 1 FROM customer_documents
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date IN (SELECT day FROM days) AND status = 'refunded')`, job, date).Scan(&refunded); err != nil {
		return fmt.Errorf("recurringjob invoice refunded: %w", err)
	}
	if !refunded {
		slog.WarnContext(ctx, "recurringjob has no paid invoice to mark refunded", "portal_invoice", invoiceID, "job", job, "date", date)
	}
	return nil
}

// CustomerUpdated overwrites RecurringJob's copy of the customer with the portal's name, email and phone.
func (c *Client) CustomerUpdated(ctx context.Context, customerID int64) error {
	return c.copyEdit(ctx, kindCustomer, customerID, `SELECT ARRAY[name, email, phone] FROM customers WHERE id = $1`,
		`UPDATE customers SET name = $2, email = $3, phone = $4, updated_at = now() WHERE id = $1`)
}

// LocationUpdated overwrites RecurringJob's copy of the address with the portal's.
func (c *Client) LocationUpdated(ctx context.Context, locationID int64) error {
	return c.copyEdit(ctx, kindLocation, locationID, `SELECT ARRAY[street, city, state, postal_code] FROM locations WHERE id = $1`,
		`UPDATE locations SET address_line1 = $2, city = $3, state = $4, zip = $5, updated_at = now() WHERE id = $1`)
}

// ServiceUpdated overwrites the name of RecurringJob's copy of the service with the portal's.
func (c *Client) ServiceUpdated(ctx context.Context, serviceID int64) error {
	return c.copyEdit(ctx, kindService, serviceID, `SELECT ARRAY[name] FROM services WHERE id = $1`,
		`UPDATE service_types SET name = $2, updated_at = now() WHERE id = $1`)
}

// copyEdit reads a portal row's current values with read and writes them to its RecurringJob copy with write. A row
// deleted since has nothing to copy, and a copy that is still to be made will be made from the current values.
func (c *Client) copyEdit(ctx context.Context, kind string, id int64, read, write string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	remote, ok, err := c.remote(ctx, kind, id)
	if err != nil || !ok {
		return err
	}
	var values []*string
	if err := c.portal.QueryRow(ctx, read, id).Scan(&values); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("recurringjob %s %d edit: %w", kind, id, err)
	}
	args := []any{remote}
	for _, v := range values {
		args = append(args, v)
	}
	if _, err := c.rj.Exec(ctx, write, args...); err != nil {
		return fmt.Errorf("recurringjob %s %d edit: %w", kind, id, err)
	}
	return nil
}

// MovedVisits lists the live bookings whose visit staff moved to a day from today on that the portal does not show yet.
// Only a visit still open on its new day counts, and one whose work started in the portal does not.
// shortcut: reads every rescheduled occurrence on each run; add an index on their status if that table gets large.
func (c *Client) MovedVisits(ctx context.Context, today time.Time) ([]model.Move, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var jobs, booked, days []string
	if err := c.rj.QueryRow(ctx, `WITH RECURSIVE moves AS (
			SELECT job_id, occurrence_date AS booked_on, rescheduled_to AS visit_on FROM job_occurrences WHERE status = 'rescheduled'
			UNION ALL
			SELECT m.job_id, m.booked_on, o.rescheduled_to FROM moves m JOIN job_occurrences o
				ON o.job_id = m.job_id AND o.occurrence_date = m.visit_on AND o.status = 'rescheduled')
		SELECT COALESCE(array_agg(m.job_id::text), '{}'), COALESCE(array_agg(m.booked_on::text), '{}'), COALESCE(array_agg(m.visit_on::text), '{}')
		FROM moves m JOIN job_occurrences o ON o.job_id = m.job_id AND o.occurrence_date = m.visit_on
		WHERE o.status IN ('unconfirmed', 'confirmed') AND m.visit_on >= $1::date`, today.Format(time.DateOnly)).Scan(&jobs, &booked, &days); err != nil {
		return nil, fmt.Errorf("recurringjob moved visits: %w", err)
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	rows, err := c.portal.Query(ctx, `SELECT b.id, b.starts_at, COALESCE(b.moved_starts_at, b.starts_at), m.visit_on::date
		FROM unnest($1::text[], $2::text[], $3::text[]) AS m(job, booked_on, visit_on)
		JOIN recurringjob_links l ON l.remote_id = m.job::uuid AND l.kind IN ('booking', 'series')
		JOIN bookings b ON l.kind = CASE WHEN b.series_id IS NULL THEN 'booking' ELSE 'series' END AND l.local_id = COALESCE(b.series_id, b.id)
			AND (b.starts_at AT TIME ZONE $4)::date = m.booked_on::date
		JOIN work_orders w ON w.booking_id = b.id AND w.status = 'scheduled'
		WHERE b.cancelled_at IS NULL AND (b.moved_starts_at AT TIME ZONE $4)::date IS DISTINCT FROM m.visit_on::date
		ORDER BY b.id`, jobs, booked, days, c.loc.String())
	if err != nil {
		return nil, fmt.Errorf("moved bookings: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Move, error) {
		var m model.Move
		err := row.Scan(&m.BookingID, &m.BookedAt, &m.KnownAt, &m.Day)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("moved bookings: %w", err)
	}
	return out, nil
}

// MovedDay returns the day staff moved the series' visit of day to, both calendar dates. ok is false when it was not
// moved, is no longer open there, or the series never reached RecurringJob.
func (c *Client) MovedDay(ctx context.Context, seriesID int64, day time.Time) (to time.Time, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, ok, err := c.remote(ctx, kindSeries, seriesID)
	if err != nil || !ok {
		return time.Time{}, false, err
	}
	err = c.rj.QueryRow(ctx, visitDays+`SELECT o.occurrence_date FROM days JOIN job_occurrences o ON o.job_id = $1 AND o.occurrence_date = days.day
		WHERE days.day > $2::date AND o.status IN ('unconfirmed', 'confirmed')`, job, day.Format(time.DateOnly)).Scan(&to)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("recurringjob moved day of series %d: %w", seriesID, err)
	}
	return to, true, nil
}

// Visits lists a customer's jobs from RecurringJob, newest first. A job that was never mirrored gives none.
// A visit staff moved is shown on its new day.
// shortcut: the newest 100 jobs, and a recurring job shows only its first date; expand occurrences when the
// portal needs a calendar.
func (c *Client) Visits(ctx context.Context, customerID int64) ([]model.Visit, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cust, ok, err := c.remote(ctx, kindCustomer, customerID)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := c.rj.Query(ctx, `SELECT j.id::text, st.name, v.day::text, to_char(j.start_time, 'HH24:MI'), j.length_minutes,
			COALESCE(o.status, j.status), j.recurrence IS NOT NULL
		FROM jobs j JOIN service_types st ON st.id = j.service_type_id
		CROSS JOIN LATERAL (
			WITH RECURSIVE days(day) AS (
				SELECT j.date
				UNION ALL
				SELECT r.rescheduled_to FROM days JOIN job_occurrences r
					ON r.job_id = j.id AND r.occurrence_date = days.day AND r.status = 'rescheduled')
			SELECT max(day) AS day FROM days) v
		LEFT JOIN job_occurrences o ON o.job_id = j.id AND o.occurrence_date = v.day
		WHERE j.customer_id = $1 ORDER BY v.day DESC, j.start_time DESC LIMIT 100`, cust)
	if err != nil {
		return nil, fmt.Errorf("recurringjob visits: %w", err)
	}
	defer rows.Close()
	var out []model.Visit
	for rows.Next() {
		var v model.Visit
		if err := rows.Scan(&v.JobID, &v.Service, &v.Date, &v.Time, &v.Minutes, &v.Status, &v.Recurring); err != nil {
			return nil, fmt.Errorf("recurringjob visits: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
