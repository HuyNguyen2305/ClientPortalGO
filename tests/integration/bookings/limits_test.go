//go:build integration

package bookings_test

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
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

func TestSkippedRecurringJobIsEmailed(t *testing.T) {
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
	w.generate(t)
	w.generate(t) // the date is not retried, so no second email

	require.Len(t, w.app.Mailer.Sent, 1)
	assert.Equal(t, "ann@example.com", w.app.Mailer.Sent[0].To)
	assert.Contains(t, w.app.Mailer.Sent[0].Body, "Weekly Service")
}
