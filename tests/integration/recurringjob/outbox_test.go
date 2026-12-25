//go:build integration

package recurringjob_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
	"clientportal/internal/repository"
	"clientportal/tests/integration/testapp"
)

// outage makes every RecurringJob step that touches jobs fail until the returned func is called.
func (w world) outage(t *testing.T) (recover func()) {
	t.Helper()
	_, err := w.app.RJ.Exec(t.Context(), `ALTER TABLE jobs RENAME TO jobs_down`)
	require.NoError(t, err)
	return func() {
		_, err := w.app.RJ.Exec(t.Context(), `ALTER TABLE jobs_down RENAME TO jobs`)
		require.NoError(t, err)
	}
}

// retry makes every waiting row due and runs what the ticker in main runs.
func (w world) retry(t *testing.T) {
	t.Helper()
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE recurringjob_outbox SET next_attempt_at = now() - interval '1 second'`)
	require.NoError(t, err)
	require.NoError(t, w.app.Jobs.RetrySyncs(t.Context()))
}

func (w world) pending(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM recurringjob_outbox`).Scan(&n))
	return n
}

// invoice converts the booking's estimate into a sent portal invoice and returns its path.
func (w world) invoice(t *testing.T, b dto.BookingResponse) (path string, id int64) {
	t.Helper()
	est := fmt.Sprintf("/api/v1/estimates/%d", b.Estimate.ID)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, est+"/accept", w.customer, nil).Code)
	rec := w.app.Do(t, http.MethodPost, est+"/convert", w.customer, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	id = testapp.Decode[dto.DocumentResponse](t, rec).ID
	path = fmt.Sprintf("/api/v1/invoices/%d", id)
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, path+"/send", w.customer, nil).Code)
	return path, id
}

func (w world) pay(t *testing.T, path string) {
	t.Helper()
	rec := w.app.Do(t, http.MethodPost, path+"/payments", w.customer, map[string]any{"amount_cents": 9000})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// draftInvoice gives every RecurringJob job a draft invoice for its first visit.
func (w world) draftInvoice(t *testing.T) {
	t.Helper()
	_, err := w.app.RJ.Exec(t.Context(), `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date)
		SELECT 'invoice', 'draft', customer_id, location_id, service_type_id, id, '{}', date FROM jobs`)
	require.NoError(t, err)
}

func (w world) sendInvoice(t *testing.T) {
	t.Helper()
	_, err := w.app.RJ.Exec(t.Context(), `UPDATE customer_documents SET status = 'sent', sent_at = now() WHERE status = 'draft'`)
	require.NoError(t, err)
}

func (w world) paid(t *testing.T) int {
	return w.count(t, `SELECT count(*) FROM customer_documents WHERE status = 'paid'`)
}

func TestABookingMadeDuringAnOutageArrivesOnce(t *testing.T) {
	w := newWorld(t)
	restore := w.outage(t)
	w.book(t, "09:30")
	require.Equal(t, 1, w.pending(t))

	require.NoError(t, w.app.Jobs.RetrySyncs(t.Context()))
	var attempts int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT attempts FROM recurringjob_outbox`).Scan(&attempts))
	assert.Equal(t, 1, attempts, "a row that just failed is not due yet")

	w.retry(t)
	require.Equal(t, 1, w.pending(t), "still down")
	restore()
	w.retry(t)
	assert.Zero(t, w.pending(t))
	assert.Len(t, w.visits(t), 1)

	// The job was written but the answer was lost: the same step again must not add a job.
	_, err := w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream) SELECT 'booking_created', id, 'booking:' || id FROM bookings`)
	require.NoError(t, err)
	w.retry(t)
	assert.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customers`))
}

func TestRetryGapsGrowToAnHour(t *testing.T) {
	w := newWorld(t)
	w.outage(t)
	w.book(t, "09:30") // the first try
	for i, want := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		if i > 0 {
			w.retry(t)
		}
		var minutes int
		require.NoError(t, w.app.Pool.QueryRow(t.Context(),
			`SELECT ceil(extract(epoch FROM next_attempt_at - now()) / 60)::int FROM recurringjob_outbox`).Scan(&minutes))
		assert.Equal(t, want, minutes, "after try %d", i+1)
	}
}

func TestABookingCancelledDuringAnOutageEndsUpCancelled(t *testing.T) {
	w := newWorld(t)
	restore := w.outage(t)
	b := w.book(t, "09:30")
	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", b.ID), w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 2, w.pending(t), "the cancel waits behind the booking")
	restore()
	w.retry(t)
	assert.Zero(t, w.pending(t))
	assert.Equal(t, "canceled", w.visits(t)[0].Status)
}

func TestAPaymentWaitsForTheRecurringJobInvoiceToBeSent(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	path, _ := w.invoice(t, b)
	w.pay(t, path)
	require.Equal(t, 1, w.pending(t), "no invoice there yet")
	w.draftInvoice(t)
	w.retry(t)
	require.Equal(t, 1, w.pending(t), "still a draft")
	w.sendInvoice(t)
	w.retry(t)
	assert.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.paid(t))
}

func TestARefundEndsThePaymentsWait(t *testing.T) {
	refunded := func(t *testing.T) (world, string) {
		w := newWorld(t)
		b := w.book(t, "09:30")
		w.draftInvoice(t)
		path, id := w.invoice(t, b)
		w.pay(t, path)
		_, err := w.app.Pool.Exec(t.Context(), `UPDATE payments SET gateway_ref = 'pi_1' WHERE billing_document_id = $1`, id)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, w.app.SignedWebhook(t, testapp.WebhookSecret, time.Now(),
			`{"id":"evt_1","type":"charge.refunded","data":{"object":{"id":"ch_1","payment_intent":"pi_1","amount_refunded":9000}}}`).Code)
		require.Equal(t, 2, w.pending(t))
		return w, path
	}
	t.Run("the invoice sent later stays unpaid", func(t *testing.T) {
		w, _ := refunded(t)
		w.sendInvoice(t)
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Zero(t, w.paid(t))
	})
	t.Run("paying again wins over the old refund", func(t *testing.T) {
		w, path := refunded(t)
		w.pay(t, path)
		w.sendInvoice(t)
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.paid(t))
	})
}

func (w world) series(t *testing.T) int64 {
	t.Helper()
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	id, _ := w.seriesFrom(t, tomorrow)
	return id
}

// seriesFrom books a weekly series whose first visit is on day and returns it with its service.
func (w world) seriesFrom(t *testing.T, day time.Time) (id, service int64) {
	t.Helper()
	rec := w.app.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{
		"name": "Weekly Service", "duration_minutes": 30, "price_cents": 9000, "repeat": map[string]any{"unit": "weekly", "every": 1},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	service = testapp.Decode[dto.ServiceResponse](t, rec).ID
	rec = w.app.Do(t, http.MethodPost, "/api/v1/booking-series", w.customer, map[string]any{
		"service_id": service, "location_id": w.location, "date": day.Format(time.DateOnly), "time": "09:00",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	return testapp.Decode[dto.SeriesResponse](t, rec).ID, service
}

func TestAWaitingPaymentDoesNotBlockEndingTheSeries(t *testing.T) {
	w := newWorld(t)
	id := w.series(t)
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	var estimate int64
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT estimate_id FROM bookings WHERE series_id = $1`, id).Scan(&estimate))
	path, _ := w.invoice(t, dto.BookingResponse{Estimate: dto.BookingEstimate{ID: estimate}})
	w.pay(t, path)
	require.Equal(t, 1, w.pending(t))

	require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
	assert.Equal(t, 1, w.pending(t), "only the payment still waits")
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsType' = 'on_date'`))
}

// A series booked, visited and ended during an outage: every later step waits for the series' own job, and the end
// is the day the customer ended it, not the day of the retry.
func TestASeriesEndedDuringAnOutageEndsOnTheSavedDay(t *testing.T) {
	w := newWorld(t)
	restore := w.outage(t)
	id := w.series(t)
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	var booking int64
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT id FROM bookings WHERE series_id = $1`, id).Scan(&booking))
	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", booking), w.customer, nil).Code)
	require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
	require.Equal(t, 3, w.pending(t))
	var ended time.Time
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `UPDATE booking_series SET first_starts_at = first_starts_at - interval '21 days',
		ended_at = ended_at - interval '10 days' RETURNING ended_at`).Scan(&ended))

	restore()
	w.retry(t)
	assert.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences WHERE status = 'canceled'`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsOnDate' = $1`, ended.In(testapp.Hours.Loc).Format(time.DateOnly)))
}

func TestTwoRetryRunsAtOnceDoNotDuplicate(t *testing.T) {
	w := newWorld(t)
	restore := w.outage(t)
	for _, at := range []string{"09:00", "10:00", "11:00"} {
		w.book(t, at)
	}
	restore()
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE recurringjob_outbox SET next_attempt_at = now() - interval '1 second'`)
	require.NoError(t, err)
	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() { errs <- w.app.Jobs.RetrySyncs(t.Context()) }()
	}
	for range n {
		require.NoError(t, <-errs)
	}
	assert.Zero(t, w.pending(t))
	assert.Equal(t, 3, w.count(t, `SELECT count(*) FROM jobs`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customers`))
}

func TestTheStepAndTheChangeCommitTogether(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30")
	undo := errors.New("undo")
	err := repository.NewBillingDocuments(w.app.Pool, 5*time.Second).WithTx(t.Context(), func(tx *repository.BillingDocuments) error {
		stream, err := tx.SaveSync(t.Context(), model.SyncBookingCreated, 1)
		require.NoError(t, err)
		require.NotEmpty(t, stream)
		return undo
	})
	require.ErrorIs(t, err, undo)
	assert.Zero(t, w.pending(t), "a rolled-back change leaves no step")

	// And the other way round: a step that cannot be saved undoes the booking.
	_, err = w.app.Pool.Exec(t.Context(), `ALTER TABLE recurringjob_outbox RENAME TO outbox_gone`)
	require.NoError(t, err)
	_, err = w.app.Jobs.Book(t.Context(), w.customer, model.BookingInput{ServiceID: w.service.ID, LocationID: w.location, Date: w.day, Time: "13:00"})
	require.Error(t, err)
	var n int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM bookings`).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestOutboxMigrationDownAndUp(t *testing.T) {
	w := newWorld(t)
	for _, dir := range []string{"down", "up"} {
		sql, err := os.ReadFile("../../../migrations/000023_recurringjob_outbox." + dir + ".sql")
		require.NoError(t, err)
		_, err = w.app.Pool.Exec(t.Context(), string(sql))
		require.NoError(t, err, dir)
	}
	assert.Zero(t, w.pending(t))
}

func TestDeletingAServiceEndsItsSeries(t *testing.T) {
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	ended := func(t *testing.T, w world, id int64) (yes bool) {
		t.Helper()
		require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT ended_at IS NOT NULL FROM booking_series WHERE id = $1`, id).Scan(&yes))
		return yes
	}
	remove := func(t *testing.T, w world, service int64) {
		t.Helper()
		require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/services/%d", service), 0, nil).Code)
	}
	const stopped = `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsType' = 'on_date'`

	t.Run("a booked visit stays and RecurringJob stops repeating", func(t *testing.T) {
		w := newWorld(t)
		id, service := w.seriesFrom(t, tomorrow)
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		remove(t, w, service)
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		assert.True(t, ended(t, w, id))
		assert.Zero(t, w.count(t, stopped), "placing jobs does not wait for RecurringJob")
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, stopped))
		var live int
		require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM bookings WHERE cancelled_at IS NULL`).Scan(&live))
		assert.Equal(t, 1, live)
	})
	t.Run("weeks before the first visit, during an outage", func(t *testing.T) {
		w := newWorld(t)
		id, service := w.seriesFrom(t, tomorrow.AddDate(0, 0, 30))
		restore := w.outage(t)
		remove(t, w, service)
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		assert.True(t, ended(t, w, id))
		w.retry(t)
		require.Equal(t, 1, w.pending(t), "RecurringJob is down")
		restore()
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, stopped))
	})
	t.Run("archiving keeps the series running", func(t *testing.T) {
		w := newWorld(t)
		id, service := w.seriesFrom(t, tomorrow)
		rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/services/%d/archive", service), 0, nil)
		require.Less(t, rec.Code, 300, rec.Body.String())
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		assert.False(t, ended(t, w, id))
		assert.Zero(t, w.pending(t))
	})
}

// RecurringJob's rule cannot end before its first visit, so a series that ends earlier has that visit cancelled.
func TestEndingASeriesBeforeItStartsCancelsItsFirstVisit(t *testing.T) {
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	endSeries := func(t *testing.T, w world, id int64) {
		t.Helper()
		require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
	}
	const cancelled = `SELECT count(*) FROM job_occurrences o JOIN jobs j ON j.id = o.job_id AND j.date = o.occurrence_date WHERE o.status = 'canceled'`

	t.Run("the customer ends it, and repeating the step changes nothing", func(t *testing.T) {
		w := newWorld(t)
		id, _ := w.seriesFrom(t, tomorrow.AddDate(0, 0, 30))
		w.draftInvoice(t)
		endSeries(t, w, id)
		_, err := w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream) VALUES ('series_ended', $1, 'series:' || $1::bigint)`, id)
		require.NoError(t, err)
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, cancelled))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences`))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE status = 'void'`))
	})
	t.Run("its service is deleted", func(t *testing.T) {
		w := newWorld(t)
		_, service := w.seriesFrom(t, tomorrow.AddDate(0, 0, 30))
		require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/services/%d", service), 0, nil).Code)
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, cancelled))
	})
	t.Run("a first visit already booked stays", func(t *testing.T) {
		w := newWorld(t)
		id := w.series(t)
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		endSeries(t, w, id)
		assert.Zero(t, w.pending(t))
		assert.Zero(t, w.count(t, `SELECT count(*) FROM job_occurrences`))
	})
	t.Run("past visits stay when it ends after it started", func(t *testing.T) {
		w := newWorld(t)
		id := w.series(t)
		_, err := w.app.RJ.Exec(t.Context(), `UPDATE jobs SET date = date - 21`)
		require.NoError(t, err)
		endSeries(t, w, id)
		assert.Zero(t, w.pending(t))
		assert.Zero(t, w.count(t, `SELECT count(*) FROM job_occurrences`))
	})
}

// A recurring visit whose time is taken is not booked, so RecurringJob must not show it either; the rest of the series
// goes on.
func TestASkippedVisitIsCancelledInRecurringJob(t *testing.T) {
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	// skip books a series and then another booking at the time of its first visit, and runs the job placement.
	skip := func(t *testing.T, w world) {
		t.Helper()
		w.seriesFrom(t, tomorrow)
		rec := w.app.Do(t, http.MethodPost, "/api/v1/bookings", w.customer, map[string]any{
			"service_id": w.service.ID, "location_id": w.location, "date": tomorrow.Format(time.DateOnly), "time": "09:00",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	}
	check := func(t *testing.T, w world) {
		t.Helper()
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences`), "only the skipped date")
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences o JOIN jobs j ON j.id = o.job_id
			WHERE o.status = 'canceled' AND o.occurrence_date = $1::date AND j.recurrence ->> 'endsType' = 'never'`, tomorrow.Format(time.DateOnly)))
	}
	t.Run("the skipped date only", func(t *testing.T) {
		w := newWorld(t)
		skip(t, w)
		w.retry(t)
		check(t, w)
	})
	t.Run("during an outage", func(t *testing.T) {
		w := newWorld(t)
		restore := w.outage(t)
		skip(t, w)
		w.retry(t)
		restore()
		w.retry(t)
		check(t, w)
	})
}

func TestPortalEditsReachRecurringJob(t *testing.T) {
	edit := func(t *testing.T, w world) {
		t.Helper()
		for path, body := range map[string]map[string]any{
			fmt.Sprintf("/api/v1/customers/%d", w.customer):  {"name": "Will Saliba", "email": "will@example.test", "phone": "210-555-0100"},
			fmt.Sprintf("/api/v1/locations/%d", w.location):  {"street": "9 New Road", "city": "Austin", "state": "TX", "postal_code": "78701"},
			fmt.Sprintf("/api/v1/services/%d", w.service.ID): {"name": "First Service", "duration_minutes": 45, "price_cents": 9000},
		} {
			rec := w.app.Do(t, http.MethodPut, path, w.customer, body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
	}
	check := func(t *testing.T, w world) {
		t.Helper()
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs j JOIN customers c ON c.id = j.customer_id
			JOIN locations l ON l.id = j.location_id JOIN service_types s ON s.id = j.service_type_id
			WHERE c.name = 'Will Saliba' AND c.email = 'will@example.test' AND c.phone = '210-555-0100'
			  AND l.address_line1 = '9 New Road' AND l.city = 'Austin' AND l.state = 'TX' AND l.zip = '78701' AND s.name = 'First Service'`))
	}

	t.Run("an edit replaces the copy, staff changes included", func(t *testing.T) {
		w := newWorld(t)
		w.book(t, "09:30")
		_, err := w.app.RJ.Exec(t.Context(), `UPDATE customers SET name = 'Staff Name', phone = '1'`)
		require.NoError(t, err)
		edit(t, w)
		require.Equal(t, 3, w.pending(t))
		w.retry(t)
		check(t, w)
	})
	t.Run("after an outage", func(t *testing.T) {
		w := newWorld(t)
		w.book(t, "09:30")
		for _, table := range []string{"customers", "locations", "service_types"} {
			_, err := w.app.RJ.Exec(t.Context(), `ALTER TABLE `+table+` RENAME TO `+table+`_down`)
			require.NoError(t, err)
		}
		edit(t, w)
		w.retry(t)
		require.Equal(t, 3, w.pending(t), "still down")
		for _, table := range []string{"customers", "locations", "service_types"} {
			_, err := w.app.RJ.Exec(t.Context(), `ALTER TABLE `+table+`_down RENAME TO `+table)
			require.NoError(t, err)
		}
		w.retry(t)
		check(t, w)
	})
	t.Run("a record RecurringJob has no copy of saves nothing, and its first booking copies the edit", func(t *testing.T) {
		w := newWorld(t)
		edit(t, w)
		require.Zero(t, w.pending(t))
		w.book(t, "09:30")
		check(t, w)
	})
	t.Run("a refused edit saves nothing", func(t *testing.T) {
		w := newWorld(t)
		w.book(t, "09:30")
		rec := w.app.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/locations/%d", w.location+1), w.customer, map[string]any{"street": "9 New Road", "city": "Austin", "state": "TX", "postal_code": "78701"})
		require.Equal(t, http.StatusNotFound, rec.Code)
		assert.Zero(t, w.pending(t))
	})
}

// Everything the portal accepts must fit RecurringJob's columns, or its bookings could never be mirrored.
func TestTheLongestPortalValuesFitRecurringJob(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30")
	x := func(n int) string { return strings.Repeat("x", n) }
	address := func(city, state, zip int) map[string]any {
		return map[string]any{"street": x(200), "city": x(city), "state": x(state), "postal_code": x(zip)}
	}
	path := fmt.Sprintf("/api/v1/locations/%d", w.location)
	for _, tooLong := range []map[string]any{address(101, 100, 20), address(100, 101, 20), address(100, 100, 21)} {
		assert.Equal(t, http.StatusBadRequest, w.app.Do(t, http.MethodPut, path, w.customer, tooLong).Code)
	}
	email := func(n int) string { // the local part is at most 64 characters, a domain label 63
		domain := x(63) + "." + x(63) + "." + x(60)
		return strings.Repeat("a", n-len(domain)-1) + "@" + domain
	}
	customer := fmt.Sprintf("/api/v1/customers/%d", w.customer)
	require.Equal(t, http.StatusBadRequest, w.app.Do(t, http.MethodPut, customer, 0, map[string]any{"name": "Will", "email": email(256)}).Code)

	require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPut, path, w.customer, address(100, 100, 20)).Code)
	rec := w.app.Do(t, http.MethodPut, customer, 0, map[string]any{"name": x(200), "phone": x(50)})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	w.retry(t)
	assert.Zero(t, w.pending(t))
}

func TestEditStepsMigrationDownKeepsTheOlderSteps(t *testing.T) {
	w := newWorld(t)
	_, err := w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream) VALUES ('customer_updated', 1, 'customer:1'), ('series_ended', 1, 'series:1')`)
	require.NoError(t, err)
	for _, dir := range []string{"down", "up"} {
		sql, err := os.ReadFile("../../../migrations/000024_recurringjob_edits." + dir + ".sql")
		require.NoError(t, err)
		_, err = w.app.Pool.Exec(t.Context(), string(sql))
		require.NoError(t, err, dir)
		assert.Equal(t, 1, w.pending(t))
	}
}
