//go:build integration

package recurringjob_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/app"
	"clientportal/internal/config"
	"clientportal/internal/dto"
	"clientportal/internal/model"
	"clientportal/internal/recurringjob"
	"clientportal/tests/integration/testapp"
)

// migrations is the RecurringJob_Go repo's migrations folder, next to this one; RECURRINGJOB_MIGRATIONS overrides it.
func migrations(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("RECURRINGJOB_MIGRATIONS")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "..", "RecurringJob_Go", "migrations")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("RecurringJob_Go migrations not found (%s): set RECURRINGJOB_MIGRATIONS", dir)
	}
	return dir
}

type world struct {
	app      *testapp.App
	customer int64
	location int64
	service  dto.ServiceResponse
	day      string
}

func newWorld(t *testing.T) world {
	t.Helper()
	app := testapp.NewWithRecurringJob(t, migrations(t))
	rec := app.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{"name": "Initial Service", "duration_minutes": 45, "price_cents": 9000})
	require.Equal(t, http.StatusCreated, rec.Code)
	svc := testapp.Decode[dto.ServiceResponse](t, rec)
	rec = app.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": "William Saliba", "email": "ws@example.test"})
	require.Equal(t, http.StatusCreated, rec.Code)
	c := testapp.Decode[dto.CustomerResponse](t, rec).ID
	rec = app.Do(t, http.MethodPost, "/api/v1/locations", c, map[string]any{"street": "West Loop 1604 South", "city": "San Antonio", "state": "TX", "postal_code": "12341"})
	require.Equal(t, http.StatusCreated, rec.Code)
	first, _ := testapp.Hours.BookableRange(time.Now())
	return world{app: app, customer: c, location: testapp.Decode[dto.LocationResponse](t, rec).ID, service: svc, day: first.AddDate(0, 0, 1).Format(time.DateOnly)}
}

func (w world) book(t *testing.T, hhmm string) dto.BookingResponse {
	t.Helper()
	rec := w.app.Do(t, http.MethodPost, "/api/v1/bookings", w.customer, map[string]any{
		"service_id": w.service.ID, "location_id": w.location, "date": w.day, "time": hhmm,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	return testapp.Decode[dto.BookingResponse](t, rec)
}

func (w world) visits(t *testing.T) []dto.VisitResponse {
	t.Helper()
	rec := w.app.Do(t, http.MethodGet, "/api/v1/visits", w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return testapp.Decode[dto.Page[dto.VisitResponse]](t, rec).Data
}

// count runs a count query on the RecurringJob schema.
func (w world) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, w.app.RJ.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

func TestBookingBecomesAJob(t *testing.T) {
	w := newWorld(t)
	assert.Empty(t, w.visits(t), "nothing is mirrored before the first booking")

	w.book(t, "09:30")

	v := w.visits(t)
	require.Len(t, v, 1)
	assert.Equal(t, dto.VisitResponse{JobID: v[0].JobID, Service: "Initial Service", Date: w.day, Time: "09:30", Minutes: 45, Status: "unconfirmed"}, v[0])
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customers WHERE name = 'William Saliba' AND email = 'ws@example.test'`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM locations WHERE address_line1 = 'West Loop 1604 South' AND city = 'San Antonio'`))

	w.book(t, "11:00") // the customer, location and service type are reused, not copied again
	assert.Len(t, w.visits(t), 2)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customers`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM service_types`))
}

func TestCancellingTheVisit(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	jobID := w.visits(t)[0].JobID

	// A draft invoice and a scheduled work order of the visit are cancelled with it.
	_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date)
		SELECT 'invoice', 'draft', customer_id, location_id, service_type_id, id, '{}', date FROM jobs WHERE id = $1`, jobID)
	require.NoError(t, err)
	_, err = w.app.RJ.Exec(t.Context(), `INSERT INTO work_orders (status, job_id, occurrence_date, job_snapshot, customer_id, location_id, service_type_id)
		SELECT 'scheduled', id, date, '{}', customer_id, location_id, service_type_id FROM jobs WHERE id = $1`, jobID)
	require.NoError(t, err)

	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", b.ID), w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, "canceled", w.visits(t)[0].Status)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences WHERE job_id = $1 AND status = 'canceled'`, jobID))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE job_id = $1 AND status = 'void'`, jobID))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM work_orders WHERE job_id = $1 AND status = 'canceled'`, jobID))
}

func TestDecliningTheEstimateCancelsTheVisit(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/estimates/%d/decline", b.Estimate.ID), w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "canceled", w.visits(t)[0].Status)
}

func TestPayingTheInvoiceMarksTheRecurringJobInvoicePaid(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	jobID := w.visits(t)[0].JobID
	// RecurringJob has issued its own invoice for the visit (the trigger numbers it when it is sent).
	_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date, sent_at)
		SELECT 'invoice', 'sent', customer_id, location_id, service_type_id, id, '{}', date, now() FROM jobs WHERE id = $1`, jobID)
	require.NoError(t, err)

	est := fmt.Sprintf("/api/v1/estimates/%d", b.Estimate.ID)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, est+"/accept", w.customer, nil).Code)
	rec := w.app.Do(t, http.MethodPost, est+"/convert", w.customer, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	inv := fmt.Sprintf("/api/v1/invoices/%d", testapp.Decode[dto.DocumentResponse](t, rec).ID)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, inv+"/send", w.customer, nil).Code)

	rec = w.app.Do(t, http.MethodPost, inv+"/payments", w.customer, map[string]any{"amount_cents": 4000})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'sent'`), "a part payment leaves it sent")

	rec = w.app.Do(t, http.MethodPost, inv+"/payments", w.customer, map[string]any{"amount_cents": 5000})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'paid' AND paid_at IS NOT NULL`))
}

func TestASeriesIsOneRepeatingJob(t *testing.T) {
	w := newWorld(t)
	rec := w.app.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{
		"name": "Weekly Service", "duration_minutes": 30, "price_cents": 4500, "repeat": map[string]any{"unit": "weekly", "every": 1},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	weekly := testapp.Decode[dto.ServiceResponse](t, rec)
	rec = w.app.Do(t, http.MethodPost, "/api/v1/booking-series", w.customer, map[string]any{
		"service_id": weekly.ID, "location_id": w.location, "date": w.day, "time": "09:00",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	series := testapp.Decode[dto.SeriesResponse](t, rec)

	v := w.visits(t)
	require.Len(t, v, 1)
	assert.True(t, v[0].Recurring)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'frequency' = 'weekly' AND recurrence ->> 'endsType' = 'never'`))

	// Placing the series' jobs adds no RecurringJob jobs: they are the series job's visits.
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))

	require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", series.ID), w.customer, nil).Code)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsType' = 'on_date' AND recurrence ->> 'endsOnDate' >= to_char(date, 'YYYY-MM-DD')`))
}

// Ending a series keeps the jobs already placed, so RecurringJob must keep repeating through the last of them.
func TestEndingASeriesKeepsThePlacedJobs(t *testing.T) {
	w := newWorld(t)
	rec := w.app.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{
		"name": "Weekly Service", "duration_minutes": 30, "price_cents": 4500, "repeat": map[string]any{"unit": "weekly", "every": 1},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	weekly := testapp.Decode[dto.ServiceResponse](t, rec)
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	day := tomorrow.Format(time.DateOnly)
	rec = w.app.Do(t, http.MethodPost, "/api/v1/booking-series", w.customer, map[string]any{
		"service_id": weekly.ID, "location_id": w.location, "date": day, "time": "09:00",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	series := testapp.Decode[dto.SeriesResponse](t, rec)

	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	var placed int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM bookings WHERE series_id = $1 AND cancelled_at IS NULL`, series.ID).Scan(&placed))
	require.Equal(t, 1, placed, "tomorrow's job is within the lead time")
	// Make the series look a week old, so the rule's start no longer hides the difference.
	_, err := w.app.RJ.Exec(t.Context(), `UPDATE jobs SET date = date - 7`)
	require.NoError(t, err)

	require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", series.ID), w.customer, nil).Code)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsType' = 'on_date' AND recurrence ->> 'endsOnDate' = $1`, day))
}

// Without RecurringJob the visits route is not registered.
func TestVisitsRouteIsOffWithoutRecurringJob(t *testing.T) {
	app := testapp.New(t)
	rec := app.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": "William Saliba", "email": "ws@example.test"})
	require.Equal(t, http.StatusCreated, rec.Code)
	c := testapp.Decode[dto.CustomerResponse](t, rec).ID
	assert.Equal(t, http.StatusNotFound, app.Do(t, http.MethodGet, "/api/v1/visits", c, nil).Code)
}

// Racing first uses of a customer, location and service must share one RecurringJob row each, the linked one, or the
// customer's visits (found through the link) go missing.
func TestRacingFirstUsesShareTheLinkedRows(t *testing.T) {
	w := newWorld(t)
	rj := recurringjob.New(w.app.RJ, w.app.Pool, testapp.Hours.Loc, 5*time.Second)
	const n = 3 // the most upcoming bookings a customer may hold
	plain := app.NewBookings(w.app.Pool, config.Config{QueryTimeout: 5 * time.Second, Hours: testapp.Hours, MaxLiveBookings: n}, w.app.Mailer)
	ids := make([]int64, n) // booked without the sync, so nothing is linked yet
	for i := range ids {
		b, err := plain.Book(t.Context(), w.customer, model.BookingInput{ServiceID: w.service.ID, LocationID: w.location, Date: w.day, Time: fmt.Sprintf("%02d:00", 9+i)})
		require.NoError(t, err)
		ids[i] = b.ID
	}
	errs := make(chan error, n)
	for _, id := range ids {
		go func() { errs <- rj.BookingCreated(t.Context(), id) }()
	}
	for range n {
		require.NoError(t, <-errs)
	}

	linked := func(kind string, local int64) string {
		var r string
		require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT remote_id::text FROM recurringjob_links WHERE kind = $1 AND local_id = $2`, kind, local).Scan(&r))
		return r
	}
	require.Equal(t, n, w.count(t, `SELECT count(*) FROM jobs`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customers`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM service_types`))
	assert.Zero(t, w.count(t, `SELECT count(*) FROM jobs WHERE customer_id::text <> $1`, linked("customer", w.customer)))
	assert.Zero(t, w.count(t, `SELECT count(*) FROM jobs WHERE location_id::text <> $1`, linked("location", w.location)))
	assert.Zero(t, w.count(t, `SELECT count(*) FROM jobs WHERE service_type_id::text <> $1`, linked("service", w.service.ID)))
}

// RecurringJob clamps a monthly day-of-month rule to short months and the portal skips them, so a series on the 31st
// is refused up front instead of being booked and silently left out of RecurringJob.
func TestSeriesRecurringJobCannotRepeatIsRefused(t *testing.T) {
	w := newWorld(t)
	rec := w.app.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{
		"name": "Monthly Service", "duration_minutes": 30, "price_cents": 4500, "repeat": map[string]any{"unit": "monthly", "every": 1},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	monthly := testapp.Decode[dto.ServiceResponse](t, rec)
	first, last := testapp.Hours.BookableRange(time.Now())
	var day time.Time
	for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
		if d.Day() == 31 { // every 90-day window holds a 31st
			day = d
			break
		}
	}
	require.False(t, day.IsZero())

	rec = w.app.Do(t, http.MethodPost, "/api/v1/booking-series", w.customer, map[string]any{
		"service_id": monthly.ID, "location_id": w.location, "date": day.Format(time.DateOnly), "time": "09:00",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "RecurringJob", "the customer is not told about the internal sync")
	var n int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM booking_series`).Scan(&n))
	assert.Zero(t, n, "a refused series is not stored")
	assert.Zero(t, w.count(t, `SELECT count(*) FROM jobs`))
}

// A wrong or unmigrated tenant schema must fail, not fall back to same-named tables in public (the portal's own).
func TestDialDoesNotFallBackToPublic(t *testing.T) {
	app := testapp.New(t)
	pool, err := recurringjob.Dial(t.Context(), app.Pool.Config().ConnString(), "no_such_schema", 1)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `SELECT 1 FROM customers`)
	assert.ErrorContains(t, err, "does not exist")
}

// warnings captures what the client logs at warn level for the rest of the test.
func warnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A retry on an invoice RecurringJob already shows paid is done; one still in draft has to wait.
func TestInvoicePaidWaitsOnlyWhenNothingWasMarkedPaid(t *testing.T) {
	// convert books the visit's estimate into a paid portal invoice and returns that invoice's id.
	convert := func(t *testing.T, w world) int64 {
		b := w.book(t, "09:30")
		est := fmt.Sprintf("/api/v1/estimates/%d", b.Estimate.ID)
		require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, est+"/accept", w.customer, nil).Code)
		rec := w.app.Do(t, http.MethodPost, est+"/convert", w.customer, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		id := testapp.Decode[dto.DocumentResponse](t, rec).ID
		_, err := w.app.Pool.Exec(t.Context(), `UPDATE billing_documents SET status = 'paid', amount_paid_cents = total_cents WHERE id = $1`, id)
		require.NoError(t, err)
		return id
	}
	// rjInvoice gives the visit's RecurringJob job an invoice in the given status.
	rjInvoice := func(t *testing.T, w world, status string) {
		_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date, sent_at)
			SELECT 'invoice', $1, customer_id, location_id, service_type_id, id, '{}', date, CASE WHEN $1 = 'draft' THEN NULL ELSE now() END FROM jobs`, status)
		require.NoError(t, err)
	}
	client := func(w world) *recurringjob.Client {
		return recurringjob.New(w.app.RJ, w.app.Pool, testapp.Hours.Loc, 5*time.Second)
	}
	t.Run("a retry on a paid invoice is done", func(t *testing.T) {
		w := newWorld(t)
		invoice := convert(t, w)
		rjInvoice(t, w, "sent")
		require.NoError(t, client(w).InvoicePaid(t.Context(), invoice))
		require.NoError(t, client(w).InvoicePaid(t.Context(), invoice))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'paid'`))
	})
	t.Run("a draft invoice waits", func(t *testing.T) {
		w := newWorld(t)
		invoice := convert(t, w)
		rjInvoice(t, w, "draft")
		require.ErrorIs(t, client(w).InvoicePaid(t.Context(), invoice), model.ErrSyncWaiting)
	})
}

// A refund at Stripe that takes all the money back marks the RecurringJob invoice refunded, which frees the visit.
func TestRefundingTheCardPaymentMarksTheRecurringJobInvoiceRefunded(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	jobID := w.visits(t)[0].JobID
	_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date, sent_at)
		SELECT 'invoice', 'sent', customer_id, location_id, service_type_id, id, '{}', date, now() FROM jobs WHERE id = $1`, jobID)
	require.NoError(t, err)

	est := fmt.Sprintf("/api/v1/estimates/%d", b.Estimate.ID)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, est+"/accept", w.customer, nil).Code)
	rec := w.app.Do(t, http.MethodPost, est+"/convert", w.customer, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	invoiceID := testapp.Decode[dto.DocumentResponse](t, rec).ID
	inv := fmt.Sprintf("/api/v1/invoices/%d", invoiceID)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, inv+"/send", w.customer, nil).Code)

	// pay by card, the saved-card way, so the payment carries the charge reference a refund event names
	gid := fmt.Sprintf("cus_%d", w.customer)
	w.app.Gateway.Cards[gid] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	require.Equal(t, http.StatusCreated, w.app.Do(t, http.MethodPost, "/api/v1/payment-methods/setup-intent", w.customer, nil).Code)
	rec = w.app.DoWith(t, http.MethodPost, inv+"/pay", w.customer, map[string]any{"payment_method_id": "pm_1"}, map[string]string{"Idempotency-Key": "k-rj"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'paid'`))

	total := testapp.Decode[dto.DocumentResponse](t, rec).TotalCents
	intent := fmt.Sprintf("pi_invoice-%d-%d-k-rj", invoiceID, total)
	refund := func(cents int64) int {
		body, err := json.Marshal(map[string]any{"id": "evt_1", "type": "charge.refunded", "data": map[string]any{"object": map[string]any{
			"id": "ch_1", "payment_intent": intent, "amount_refunded": cents}}})
		require.NoError(t, err)
		return w.app.SignedWebhook(t, testapp.WebhookSecret, time.Now(), string(body)).Code
	}

	assert.Equal(t, http.StatusOK, refund(total/2))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'paid'`), "a partial refund changes nothing")

	for range 2 {
		assert.Equal(t, http.StatusOK, refund(total))
	}
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'refunded' AND refunded_at IS NOT NULL AND paid_at IS NOT NULL`))
	assert.Zero(t, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'paid'`))
}

// InvoiceRefunded only moves a paid RecurringJob invoice; a repeat is quiet, anything else is logged.
func TestInvoiceRefundedWarnsOnlyWhenNothingWasMarkedRefunded(t *testing.T) {
	convert := func(t *testing.T, w world) int64 {
		b := w.book(t, "09:30")
		est := fmt.Sprintf("/api/v1/estimates/%d", b.Estimate.ID)
		require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, est+"/accept", w.customer, nil).Code)
		rec := w.app.Do(t, http.MethodPost, est+"/convert", w.customer, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		return testapp.Decode[dto.DocumentResponse](t, rec).ID
	}
	rjInvoice := func(t *testing.T, w world, status string) {
		_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date, sent_at, paid_at)
			SELECT 'invoice', $1, customer_id, location_id, service_type_id, id, '{}', date,
			       CASE WHEN $1 = 'draft' THEN NULL ELSE now() END, CASE WHEN $1 IN ('paid', 'refunded') THEN now() END FROM jobs`, status)
		require.NoError(t, err)
		if status == "refunded" {
			_, err = w.app.RJ.Exec(t.Context(), `UPDATE customer_documents SET refunded_at = now() WHERE status = 'refunded'`)
			require.NoError(t, err)
		}
	}
	client := func(w world) *recurringjob.Client {
		return recurringjob.New(w.app.RJ, w.app.Pool, testapp.Hours.Loc, 5*time.Second)
	}
	const warning = "no paid invoice to mark refunded"

	t.Run("a paid invoice is refunded, and a retry is quiet", func(t *testing.T) {
		w := newWorld(t)
		invoice := convert(t, w)
		rjInvoice(t, w, "paid")
		logs := warnings(t)
		require.NoError(t, client(w).InvoiceRefunded(t.Context(), invoice))
		require.NoError(t, client(w).InvoiceRefunded(t.Context(), invoice))
		assert.NotContains(t, logs.String(), warning)
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'refunded'`))
	})
	t.Run("an invoice that was never paid is left alone and logged", func(t *testing.T) {
		for _, status := range []string{"sent", "draft"} {
			w := newWorld(t)
			invoice := convert(t, w)
			rjInvoice(t, w, status)
			logs := warnings(t)
			require.NoError(t, client(w).InvoiceRefunded(t.Context(), invoice))
			assert.Contains(t, logs.String(), warning, status)
			assert.Equal(t, 1, w.count(t, fmt.Sprintf(`SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = '%s'`, status)))
		}
	})
	t.Run("a visit with no RecurringJob invoice at all is logged", func(t *testing.T) {
		w := newWorld(t)
		invoice := convert(t, w)
		logs := warnings(t)
		require.NoError(t, client(w).InvoiceRefunded(t.Context(), invoice))
		assert.Contains(t, logs.String(), warning)
	})
}
