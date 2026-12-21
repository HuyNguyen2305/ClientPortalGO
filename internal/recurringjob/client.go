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
}

// New returns a client over the RecurringJob pool (from Dial) and the portal database; each call gets timeout.
func New(rj *pgxpool.Pool, portal db.DBTX, loc *time.Location, timeout time.Duration) *Client {
	return &Client{rj: rj, begin: rj.Begin, portal: portal, loc: loc, timeout: timeout}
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

// ensure returns the RecurringJob id linked to a portal row, creating the row and the link on first use.
// When two first uses race, both create a row but only one link wins; both callers get the winner's id, so their
// jobs hang off the same linked row.
// shortcut: the loser's row, and one left by a failure between creating it and writing the link, stay unlinked
// duplicates in RecurringJob; add an advisory lock or an outbox if staff ever trip over them.
func (c *Client) ensure(ctx context.Context, kind string, id int64, create func() (string, error)) (string, error) {
	if r, ok, err := c.remote(ctx, kind, id); err != nil || ok {
		return r, err
	}
	r, err := create()
	if err != nil {
		return "", err
	}
	// The no-op UPDATE makes RETURNING give the existing row's id when the link is already there.
	if err := c.portal.QueryRow(ctx, `INSERT INTO recurringjob_links (kind, local_id, remote_id) VALUES ($1, $2, $3)
		ON CONFLICT (kind, local_id) DO UPDATE SET kind = EXCLUDED.kind RETURNING remote_id::text`, kind, id, r).Scan(&r); err != nil {
		return "", fmt.Errorf("recurringjob link %s %d: %w", kind, id, err)
	}
	return r, nil
}

// customer, location and serviceType copy the portal row once, at first use.
// shortcut: a later edit of the portal row (name, address, service name) is not sent, so new jobs keep the old
// values; update the linked RecurringJob row from the edit handlers if staff dispatch from stale data.
func (c *Client) customer(ctx context.Context, id int64) (string, error) {
	return c.ensure(ctx, kindCustomer, id, func() (string, error) {
		var name string
		var email, phone *string
		if err := c.portal.QueryRow(ctx, `SELECT name, email, phone FROM customers WHERE id = $1`, id).Scan(&name, &email, &phone); err != nil {
			return "", fmt.Errorf("recurringjob customer %d: %w", id, err)
		}
		var r string
		err := c.rj.QueryRow(ctx, `INSERT INTO customers (name, email, phone) VALUES ($1, $2, $3) RETURNING id::text`, name, email, phone).Scan(&r)
		return r, err
	})
}

func (c *Client) location(ctx context.Context, id int64) (string, error) {
	return c.ensure(ctx, kindLocation, id, func() (string, error) {
		var customerID int64
		var street, city, state, zip string
		if err := c.portal.QueryRow(ctx, `SELECT customer_id, street, city, state, postal_code FROM locations WHERE id = $1`, id).
			Scan(&customerID, &street, &city, &state, &zip); err != nil {
			return "", fmt.Errorf("recurringjob location %d: %w", id, err)
		}
		cust, err := c.customer(ctx, customerID)
		if err != nil {
			return "", err
		}
		var r string
		err = c.rj.QueryRow(ctx, `INSERT INTO locations (customer_id, address_line1, city, state, zip) VALUES ($1, $2, $3, $4, $5) RETURNING id::text`,
			cust, street, city, state, zip).Scan(&r)
		return r, err
	})
}

func (c *Client) serviceType(ctx context.Context, svc model.Service) (string, error) {
	return c.ensure(ctx, kindService, svc.ID, func() (string, error) {
		var r string
		err := c.rj.QueryRow(ctx, `INSERT INTO service_types (name) VALUES ($1) RETURNING id::text`, svc.Name).Scan(&r)
		return r, err
	})
}

// job inserts an unconfirmed job for the first visit at start; rule is nil for a single visit.
func (c *Client) job(ctx context.Context, customerID, locationID int64, svc model.Service, start time.Time, rule []byte) (string, error) {
	cust, err := c.customer(ctx, customerID)
	if err != nil {
		return "", err
	}
	loc, err := c.location(ctx, locationID)
	if err != nil {
		return "", err
	}
	st, err := c.serviceType(ctx, svc)
	if err != nil {
		return "", err
	}
	local := start.In(c.loc)
	var id string
	err = c.rj.QueryRow(ctx, `INSERT INTO jobs (customer_id, location_id, service_type_id, date, start_time, length_minutes, status, recurrence)
		VALUES ($1, $2, $3, $4::date, $5::time, $6, 'unconfirmed', $7) RETURNING id::text`,
		cust, loc, st, local.Format(time.DateOnly), local.Format(time.TimeOnly), svc.DurationMinutes, rule).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("recurringjob job: %w", err)
	}
	return id, nil
}

// BookingCreated gives a single booking its own job. It is a no-op once the booking is linked.
func (c *Client) BookingCreated(ctx context.Context, b model.Booking) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, err := c.ensure(ctx, kindBooking, b.ID, func() (string, error) {
		return c.job(ctx, b.CustomerID, b.Location.ID, b.Service, b.StartsAt, nil)
	})
	return err
}

// CheckSeries reports whether a series of svc starting at first has a RecurringJob rule that repeats it exactly.
func (c *Client) CheckSeries(svc model.Service, first time.Time) error {
	_, err := RuleJSON(svc.Recurrence, first.In(c.loc))
	return err
}

// SeriesCreated gives a recurring series one job whose recurrence repeats it; the series' bookings are that job's
// visits, so they get no job of their own.
// shortcut: the rule is copied at booking; the portal places later jobs from the service's current repeat, so editing
// that repeat leaves RecurringJob on the old rule; re-send the rule for running series when a service is edited.
func (c *Client) SeriesCreated(ctx context.Context, seriesID, customerID, locationID int64, svc model.Service, first time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	rule, err := RuleJSON(svc.Recurrence, first.In(c.loc))
	if err != nil {
		return err
	}
	_, err = c.ensure(ctx, kindSeries, seriesID, func() (string, error) {
		return c.job(ctx, customerID, locationID, svc, first, rule)
	})
	return err
}

// SeriesEnded stops the series' job from repeating past today, or past the series' last live booking when the portal
// already placed jobs further out (ending a series keeps those). A series that never reached RecurringJob is ignored.
func (c *Client) SeriesEnded(ctx context.Context, seriesID int64, today time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, ok, err := c.remote(ctx, kindSeries, seriesID)
	if err != nil || !ok {
		return err
	}
	var last *time.Time
	if err := c.portal.QueryRow(ctx, `SELECT max(starts_at) FROM bookings WHERE series_id = $1 AND cancelled_at IS NULL`, seriesID).Scan(&last); err != nil {
		return fmt.Errorf("recurringjob end series %d: %w", seriesID, err)
	}
	end := today
	if last != nil && last.After(end) {
		end = *last
	}
	_, err = c.rj.Exec(ctx, `UPDATE jobs SET updated_at = now(),
		recurrence = (recurrence - 'endsAfterCount') || jsonb_build_object('endsType', 'on_date', 'endsOnDate', to_char(greatest($2::date, date), 'YYYY-MM-DD'))
		WHERE id = $1 AND recurrence IS NOT NULL`, job, end.In(c.loc).Format(time.DateOnly))
	if err != nil {
		return fmt.Errorf("recurringjob end series %d: %w", seriesID, err)
	}
	return nil
}

// visitOf finds the RecurringJob job and the visit date a portal booking maps to, via the estimate it created.
// ok is false when the booking never reached RecurringJob.
func (c *Client) visitOf(ctx context.Context, query string, id int64) (job, date string, ok bool, err error) {
	var bookingID int64
	var seriesID *int64
	var start time.Time
	if err = c.portal.QueryRow(ctx, query, id).Scan(&bookingID, &seriesID, &start); errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	} else if err != nil {
		return "", "", false, fmt.Errorf("recurringjob visit: %w", err)
	}
	kind, local := kindBooking, bookingID
	if seriesID != nil {
		kind, local = kindSeries, *seriesID
	}
	if job, ok, err = c.remote(ctx, kind, local); err != nil || !ok {
		return "", "", false, err
	}
	return job, start.In(c.loc).Format(time.DateOnly), true, nil
}

// EstimateCancelled cancels the visit of a booking whose estimate was declined or cancelled: its occurrence, the
// unpaid invoices and the unfinished work orders of that visit, under the occurrence lock RecurringJob uses.
func (c *Client) EstimateCancelled(ctx context.Context, estimateID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `SELECT id, series_id, starts_at FROM bookings WHERE estimate_id = $1`, estimateID)
	if err != nil || !ok {
		return err
	}
	tx, err := c.begin(ctx)
	if err != nil {
		return fmt.Errorf("recurringjob cancel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{
		`SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':' || $1::text || ':' || $2::text, 0))`,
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

// InvoicePaid marks the RecurringJob invoice of a fully paid portal invoice paid. It does nothing when RecurringJob
// has no sent invoice for that visit (not created yet, still a draft, or already paid): RecurringJob numbers an
// invoice when it is sent, so a draft cannot jump to paid.
// shortcut: a payment made while that invoice is still a draft is only logged, never replayed; add the outbox
// from mirror() if staff end up chasing paid customers.
func (c *Client) InvoicePaid(ctx context.Context, invoiceID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `SELECT b.id, b.series_id, b.starts_at FROM billing_documents d
		JOIN bookings b ON b.estimate_id = d.converted_from_id WHERE d.id = $1`, invoiceID)
	if err != nil || !ok {
		return err
	}
	tag, err := c.rj.Exec(ctx, `UPDATE customer_documents SET status = 'paid', paid_at = now(), updated_at = now()
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date = $2::date AND status = 'sent'`, job, date)
	if err != nil {
		return fmt.Errorf("recurringjob invoice paid: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// Nothing was sent. A retry on an invoice already marked paid is fine; otherwise staff will see it unpaid, so say so.
	var paid bool
	if err := c.rj.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customer_documents
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date = $2::date AND status = 'paid')`, job, date).Scan(&paid); err != nil {
		return fmt.Errorf("recurringjob invoice paid: %w", err)
	}
	if !paid {
		slog.WarnContext(ctx, "recurringjob has no sent invoice to mark paid", "portal_invoice", invoiceID, "job", job, "date", date)
	}
	return nil
}

// InvoiceRefunded marks the RecurringJob invoice of a portal invoice whose money all went back refunded, which also
// frees the visit for a new invoice. It does nothing to an invoice that is not paid: one still sent or in draft was
// never paid there, and a refunded one is a repeat.
func (c *Client) InvoiceRefunded(ctx context.Context, invoiceID int64) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	job, date, ok, err := c.visitOf(ctx, `SELECT b.id, b.series_id, b.starts_at FROM billing_documents d
		JOIN bookings b ON b.estimate_id = d.converted_from_id WHERE d.id = $1`, invoiceID)
	if err != nil || !ok {
		return err
	}
	tag, err := c.rj.Exec(ctx, `UPDATE customer_documents SET status = 'refunded', refunded_at = now(), updated_at = now()
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date = $2::date AND status = 'paid'`, job, date)
	if err != nil {
		return fmt.Errorf("recurringjob invoice refunded: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var refunded bool
	if err := c.rj.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customer_documents
		WHERE type = 'invoice' AND job_id = $1 AND occurrence_date = $2::date AND status = 'refunded')`, job, date).Scan(&refunded); err != nil {
		return fmt.Errorf("recurringjob invoice refunded: %w", err)
	}
	if !refunded {
		slog.WarnContext(ctx, "recurringjob has no paid invoice to mark refunded", "portal_invoice", invoiceID, "job", job, "date", date)
	}
	return nil
}

// Visits lists a customer's jobs from RecurringJob, newest first. A job that was never mirrored gives none.
// shortcut: the newest 100 jobs, and a recurring job shows only its first date; expand occurrences when the
// portal needs a calendar.
func (c *Client) Visits(ctx context.Context, customerID int64) ([]model.Visit, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cust, ok, err := c.remote(ctx, kindCustomer, customerID)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := c.rj.Query(ctx, `SELECT j.id::text, st.name, j.date::text, to_char(j.start_time, 'HH24:MI'), j.length_minutes,
			COALESCE(o.status, j.status), j.recurrence IS NOT NULL
		FROM jobs j JOIN service_types st ON st.id = j.service_type_id
		LEFT JOIN job_occurrences o ON o.job_id = j.id AND o.occurrence_date = j.date
		WHERE j.customer_id = $1 ORDER BY j.date DESC, j.start_time DESC LIMIT 100`, cust)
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
