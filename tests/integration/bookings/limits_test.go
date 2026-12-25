//go:build integration

package bookings_test

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
	"clientportal/internal/repository"
	"clientportal/tests/integration/testapp"
)

// parallel runs fn(0..n-1) at once and returns what each returned.
func parallel(n int, fn func(i int) int) []int {
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = fn(i)
		}()
	}
	wg.Wait()
	return codes
}

func count(codes []int, want int) (n int) {
	for _, c := range codes {
		if c == want {
			n++
		}
	}
	return n
}

func TestConcurrentRequestsOfOneCustomerRespectTheLimits(t *testing.T) {
	t.Run("a double request books one series, not two", func(t *testing.T) {
		w := newWorld(t)
		weekly := w.template(t, map[string]any{
			"name": "Weekly Service", "duration_minutes": 30, "price_cents": 4500,
			"repeat": map[string]any{"unit": "weekly", "every": 1},
		})
		codes := parallel(4, func(i int) int {
			code, _ := w.bookSeries(t, w.customer, w.location, weekly.ID, tomorrow(), fmt.Sprintf("%02d:00", 8+i))
			return code
		})
		assert.Equal(t, 1, count(codes, http.StatusCreated), "codes %v", codes)
		assert.Equal(t, 3, count(codes, http.StatusConflict), "codes %v", codes)
		var running int
		require.NoError(t, w.app.Pool.QueryRow(t.Context(),
			`SELECT count(*) FROM booking_series WHERE customer_id = $1 AND ended_at IS NULL`, w.customer).Scan(&running))
		assert.Equal(t, 1, running)
	})

	t.Run("parallel bookings stop at the cap", func(t *testing.T) {
		w := newWorld(t) // the test API allows 3 upcoming bookings
		times := []string{"07:00", "08:00", "09:00", "10:00", "11:00", "12:00"}
		codes := parallel(len(times), func(i int) int { return w.book(t, w.customer, w.location, times[i]).code })
		assert.Equal(t, 3, count(codes, http.StatusCreated), "codes %v", codes)
		assert.Equal(t, 3, count(codes, http.StatusConflict), "codes %v", codes)
	})
}

func TestSeriesCap(t *testing.T) {
	w := newWorld(t)
	var codes []int
	for i := range 4 { // three allowed, so the fourth template's series is refused
		tpl := w.template(t, map[string]any{
			"name": fmt.Sprintf("Weekly %d", i), "duration_minutes": 30, "price_cents": 100,
			"repeat": map[string]any{"unit": "weekly", "every": 1},
		})
		code, _ := w.bookSeries(t, w.customer, w.location, tpl.ID, tomorrow(), fmt.Sprintf("%02d:00", 8+i))
		codes = append(codes, code)
	}
	assert.Equal(t, []int{http.StatusCreated, http.StatusCreated, http.StatusCreated, http.StatusConflict}, codes)
}

func TestCancelAfterWorkStartedLeavesTheEstimateAlone(t *testing.T) {
	w := newWorld(t)
	r := w.book(t, w.customer, w.location, "09:00")
	require.Equal(t, http.StatusCreated, r.code, r.body)
	require.Equal(t, http.StatusNoContent,
		w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/start", r.booking.ID), 0, nil).Code)

	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", r.booking.ID), w.customer, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)

	var status string
	require.NoError(t, w.app.Pool.QueryRow(t.Context(),
		`SELECT status FROM billing_documents WHERE id = $1`, r.booking.Estimate.ID).Scan(&status))
	assert.Equal(t, "open", status)
}

// takenSeries is a world where the first visit of Ann's new weekly series falls on a slot another customer holds.
func takenSeries(t *testing.T) world {
	t.Helper()
	w := newWorld(t)
	weekly := w.template(t, map[string]any{
		"name": "Weekly Service", "duration_minutes": 30, "price_cents": 4500,
		"repeat": map[string]any{"unit": "weekly", "every": 1},
	})
	// A customer with an email, and another customer who holds the series' slot.
	rec := w.app.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": "Ann", "email": "ann@example.com"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	ann := testapp.Decode[dto.CustomerResponse](t, rec).ID
	rec = w.app.Do(t, http.MethodPost, "/api/v1/locations", ann, map[string]any{
		"street": "West Loop 1604 South", "city": "San Antonio", "state": "TX", "postal_code": "12341"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	annLoc := testapp.Decode[dto.LocationResponse](t, rec).ID

	other, otherLoc := newCustomer(t, w.app, "B")
	require.Equal(t, http.StatusCreated, w.app.Do(t, http.MethodPost, "/api/v1/bookings", other, map[string]any{
		"service_id": w.service.ID, "location_id": otherLoc, "date": tomorrow(), "time": "09:00"}).Code)

	code, _ := w.bookSeries(t, ann, annLoc, weekly.ID, tomorrow(), "09:15")
	require.Equal(t, http.StatusCreated, code)
	return w
}

func TestSkippedRecurringJobIsEmailed(t *testing.T) {
	w := takenSeries(t)
	w.generate(t)
	w.generate(t) // the date is not retried, so no second email

	require.Len(t, w.app.Mailer.Sent, 1)
	assert.Equal(t, "ann@example.com", w.app.Mailer.Sent[0].To)
	assert.Contains(t, w.app.Mailer.Sent[0].Body, "Weekly Service")
}

func (w world) savedEmails(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM email_outbox`).Scan(&n))
	return n
}

func TestSkippedJobEmailIsRetried(t *testing.T) {
	w := takenSeries(t)
	w.app.Mailer.Err = errors.New("provider down")
	w.generate(t)
	assert.Equal(t, 1, w.savedEmails(t), "the failed email is kept")
	var through time.Time
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT generated_through FROM booking_series`).Scan(&through))
	assert.Equal(t, tomorrow(), through.Format(time.DateOnly), "the visit is skipped all the same")

	w.app.Mailer.Err = nil
	w.generate(t)
	assert.Empty(t, w.app.Mailer.Sent, "not before its next try")

	_, err := w.app.Pool.Exec(t.Context(), `UPDATE email_outbox SET next_attempt_at = now()`)
	require.NoError(t, err)
	_, err = w.app.Pool.Exec(t.Context(), `UPDATE customers SET email = 'new@example.com' WHERE email = 'ann@example.com'`)
	require.NoError(t, err)
	w.generate(t)
	w.generate(t)
	require.Len(t, w.app.Mailer.Sent, 1)
	assert.Equal(t, "new@example.com", w.app.Mailer.Sent[0].To, "the address is read at each try")
	assert.Zero(t, w.savedEmails(t))
}

func TestSkippedJobEmailIsSavedWithTheSkip(t *testing.T) {
	w := takenSeries(t)
	exec := func(sql string) {
		t.Helper()
		_, err := w.app.Pool.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec(`ALTER TABLE booking_series ADD CONSTRAINT stay CHECK (generated_through < DATE '` + tomorrow() + `')`)
	require.Error(t, w.app.Jobs.GenerateDue(t.Context()), "the cursor cannot move")
	assert.Zero(t, w.savedEmails(t), "a rolled-back run saves no email")
	assert.Empty(t, w.app.Mailer.Sent)

	exec(`ALTER TABLE booking_series DROP CONSTRAINT stay`)
	w.generate(t)
	assert.Len(t, w.app.Mailer.Sent, 1)
}

func TestSavedEmailIsSentOnceByTwoInstances(t *testing.T) {
	w := takenSeries(t)
	w.app.Mailer.Err = errors.New("provider down")
	w.generate(t)
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE email_outbox SET next_attempt_at = now()`)
	require.NoError(t, err)
	repo := repository.NewBillingDocuments(w.app.Pool, 5*time.Second)
	claimed := parallel(4, func(int) int {
		if _, err := repo.ClaimEmail(t.Context()); err != nil {
			assert.ErrorIs(t, err, model.ErrNotFound)
			return 0
		}
		return 1
	})
	assert.Equal(t, 1, count(claimed, 1))
}

func TestDecliningAnEstimateAfterWorkStartedIsRefused(t *testing.T) {
	w := newWorld(t)
	r := w.book(t, w.customer, w.location, "09:00")
	require.Equal(t, http.StatusCreated, r.code, r.body)
	require.Equal(t, http.StatusNoContent,
		w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/start", r.booking.ID), 0, nil).Code)

	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/estimates/%d/decline", r.booking.Estimate.ID), w.customer, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	var status string
	require.NoError(t, w.app.Pool.QueryRow(t.Context(),
		`SELECT status FROM billing_documents WHERE id = $1`, r.booking.Estimate.ID).Scan(&status))
	assert.Equal(t, "open", status, "the estimate of a visit in progress stays")
}

// Staff starting the work and the customer cancelling the visit at the same moment must end in one state or the
// other, never half of each, and never in a database deadlock.
func TestStartAndCancelRacingLeaveOneConsistentState(t *testing.T) {
	w := newWorld(t)
	first, _ := testapp.Hours.BookableRange(time.Now())
	for round := range 30 {
		customer, location := newCustomer(t, w.app, fmt.Sprintf("Racer %d", round))
		rec := w.app.Do(t, http.MethodPost, "/api/v1/bookings", customer, map[string]any{
			"service_id": w.service.ID, "location_id": location,
			"date": first.AddDate(0, 0, 1+round).Format(time.DateOnly), "time": "09:00",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		b := testapp.Decode[dto.BookingResponse](t, rec)

		codes := make([]int, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			codes[0] = w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/start", b.ID), 0, nil).Code
		}()
		go func() {
			defer wg.Done()
			codes[1] = w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", b.ID), customer, nil).Code
		}()
		wg.Wait()

		var cancelled bool
		var work, estimate string
		require.NoError(t, w.app.Pool.QueryRow(t.Context(),
			`SELECT bk.cancelled_at IS NOT NULL, wo.status, e.status
			 FROM bookings bk JOIN work_orders wo ON wo.booking_id = bk.id JOIN billing_documents e ON e.id = bk.estimate_id
			 WHERE bk.id = $1`, b.ID).Scan(&cancelled, &work, &estimate))
		started := codes[0] == http.StatusNoContent
		assert.NotContains(t, codes, http.StatusInternalServerError, "round %d: %v", round, codes)
		if started {
			assert.Equal(t, []any{false, "in_progress", "open"}, []any{cancelled, work, estimate}, "round %d: %v", round, codes)
			assert.Equal(t, http.StatusConflict, codes[1], "round %d", round)
		} else {
			assert.Equal(t, []any{true, "scheduled", "declined"}, []any{cancelled, work, estimate}, "round %d: %v", round, codes)
			assert.Equal(t, http.StatusConflict, codes[0], "round %d", round)
		}
	}
}

// A Start that holds the booking while Cancel runs: Cancel must wait, then see the work started and refuse.
// Run without the booking lock in CancelBookingForEstimate and Cancel declines the estimate of a visit in progress.
func TestCancelWaitsForAStartInFlight(t *testing.T) {
	w := newWorld(t)
	r := w.book(t, w.customer, w.location, "09:00")
	require.Equal(t, http.StatusCreated, r.code, r.body)

	tx, err := w.app.Pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	_, err = tx.Exec(t.Context(), `SELECT 1 FROM bookings WHERE id = $1 FOR UPDATE`, r.booking.ID)
	require.NoError(t, err)

	done := make(chan int, 1)
	go func() {
		done <- w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", r.booking.ID), w.customer, nil).Code
	}()
	select {
	case code := <-done:
		t.Fatalf("cancel did not wait for the booking lock, it answered %d", code)
	case <-time.After(500 * time.Millisecond):
	}
	_, err = tx.Exec(t.Context(), `UPDATE work_orders SET status = 'in_progress' WHERE booking_id = $1`, r.booking.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))

	assert.Equal(t, http.StatusConflict, <-done)
	var status string
	require.NoError(t, w.app.Pool.QueryRow(t.Context(),
		`SELECT status FROM billing_documents WHERE id = $1`, r.booking.Estimate.ID).Scan(&status))
	assert.Equal(t, "open", status)
}

// Two cancels of one booking at once: the second waits on the estimate lock, then finds it declined.
// Run without that lock and both could pass the checks, or the loser could be told the work had started.
func TestDoubleCancelRacingAnswersOneOKOneConflict(t *testing.T) {
	w := newWorld(t)
	first, _ := testapp.Hours.BookableRange(time.Now())
	for round := range 20 {
		customer, location := newCustomer(t, w.app, fmt.Sprintf("Double %d", round))
		rec := w.app.Do(t, http.MethodPost, "/api/v1/bookings", customer, map[string]any{
			"service_id": w.service.ID, "location_id": location,
			"date": first.AddDate(0, 0, 1+round).Format(time.DateOnly), "time": "09:00",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		b := testapp.Decode[dto.BookingResponse](t, rec)

		codes := parallel(2, func(int) int {
			return w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", b.ID), customer, nil).Code
		})
		assert.Equal(t, 1, count(codes, http.StatusOK), "round %d: %v", round, codes)
		assert.Equal(t, 1, count(codes, http.StatusConflict), "round %d: %v", round, codes)

		var estimate string
		require.NoError(t, w.app.Pool.QueryRow(t.Context(),
			`SELECT status FROM billing_documents WHERE id = $1`, b.Estimate.ID).Scan(&estimate))
		assert.Equal(t, "declined", estimate, "round %d", round)
	}
}
