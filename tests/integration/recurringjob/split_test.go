//go:build integration

package recurringjob_test

import (
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/tests/integration/testapp"
)

// setRepeat edits the weekly service of seriesFrom.
func (w world) setRepeat(t *testing.T, service int64, minutes int, repeat map[string]any) int {
	t.Helper()
	return w.app.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/services/%d", service), 0,
		map[string]any{"name": "Weekly Service", "duration_minutes": minutes, "price_cents": 9000, "repeat": repeat}).Code
}

// begun books a weekly series from tomorrow and places its first visit.
func (w world) begun(t *testing.T) (id, service int64, first time.Time) {
	t.Helper()
	first, _ = testapp.Hours.BookableRange(time.Now())
	id, service = w.seriesFrom(t, first)
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	return id, service, first
}

func (w world) portal(t *testing.T, query string, args ...any) (n int64) {
	t.Helper()
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

const (
	daily  = "daily"
	oldJob = `SELECT count(*) FROM jobs WHERE recurrence ->> 'frequency' = 'weekly' AND date = $1::date AND recurrence ->> 'endsOnDate' = $1::text`
	newJob = `SELECT count(*) FROM jobs WHERE recurrence ->> 'frequency' = $2 AND recurrence ->> 'endsType' = 'never' AND date = $1::date`
)

func TestChangingTheRepeatRuleSplitsARunningSeries(t *testing.T) {
	for _, outage := range []bool{false, true} {
		t.Run(fmt.Sprintf("outage %t", outage), func(t *testing.T) {
			w := newWorld(t)
			restore := func() {}
			if outage { // the series itself never reached RecurringJob either, so its old rule must be remembered
				restore = w.outage(t)
			}
			id, service, first := w.begun(t)
			require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 2}))
			if outage { // let the failed tries age, so the split does not take them for running ones
				w.retry(t)
				_, err := w.app.Pool.Exec(t.Context(), `UPDATE recurringjob_outbox SET claimed_at = claimed_at - interval '1 hour'`)
				require.NoError(t, err)
			}
			require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
			restore()
			w.retry(t)
			require.Zero(t, w.pending(t))

			day, next := first.Format(time.DateOnly), first.AddDate(0, 0, 2).Format(time.DateOnly)
			assert.Equal(t, 2, w.count(t, `SELECT count(*) FROM jobs`))
			assert.Equal(t, 1, w.count(t, oldJob, day), "the placed visit keeps the old rule, which ends with it")
			assert.Equal(t, 1, w.count(t, newJob, next, daily), "the new rule starts at the next visit, so nothing is overdue")

			// The customer's series number is the running half; the visit moved to the ended half.
			assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM booking_series WHERE id = $1 AND ended_at IS NULL`, id))
			assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM bookings b JOIN booking_series s ON s.id = b.series_id WHERE s.id <> $1 AND s.ended_at IS NOT NULL`, id))
			assert.EqualValues(t, 1, w.portal(t, `SELECT count(DISTINCT created_at) FROM booking_series`), "the ended half is not a new series")
			require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
			assert.EqualValues(t, 2, w.portal(t, `SELECT count(*) FROM booking_series`), "one edit, one split")

			// Cancelling the visit from before the split reaches the old job.
			booking := w.portal(t, `SELECT id FROM bookings`)
			require.Equal(t, http.StatusOK, w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", booking), w.customer, nil).Code)
			assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences o JOIN jobs j ON j.id = o.job_id WHERE o.status = 'canceled' AND j.recurrence ->> 'frequency' = 'weekly'`))

			// Ending the series by its old number ends the new job.
			require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
			assert.Zero(t, w.pending(t))
			assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'frequency' = 'daily' AND recurrence ->> 'endsType' = 'on_date'`))
		})
	}
}

func TestAPaymentForAVisitFromBeforeTheSplitReachesTheOldJob(t *testing.T) {
	w := newWorld(t)
	_, service, _ := w.begun(t)
	path, invoice := w.invoice(t, dto.BookingResponse{Estimate: dto.BookingEstimate{ID: w.portal(t, `SELECT estimate_id FROM bookings`)}})
	w.pay(t, path)
	require.Equal(t, 1, w.pending(t), "waiting for staff")
	w.draftInvoice(t)
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE recurringjob_outbox SET claimed_at = claimed_at - interval '1 hour'`)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 1}))
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	w.sendInvoice(t)
	w.retry(t)
	require.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.paid(t))

	_, err = w.app.Pool.Exec(t.Context(), `UPDATE payments SET gateway_ref = 'pi_1' WHERE billing_document_id = $1`, invoice)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, w.app.SignedWebhook(t, testapp.WebhookSecret, time.Now(),
		`{"id":"evt_1","type":"charge.refunded","data":{"object":{"id":"ch_1","payment_intent":"pi_1","amount_refunded":9000}}}`).Code)
	assert.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE status = 'refunded'`))
}

func TestASplitCountsThePlacedVisits(t *testing.T) {
	const left = `SELECT count(*) FROM jobs WHERE recurrence ->> 'frequency' = 'daily' AND (recurrence ->> 'endsAfterCount')::int = 2`
	w := newWorld(t)
	id, service, _ := w.begun(t)
	require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 1, "ends": "after", "ends_after": 3}))
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	w.retry(t)
	require.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.count(t, left), "one of the three is placed")
	assert.EqualValues(t, 1, w.portal(t, `SELECT prior_visits FROM booking_series WHERE id = $1`, id))

	t.Run("a rule that is already used up ends the series", func(t *testing.T) {
		w := newWorld(t)
		id, service, _ := w.begun(t)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 1, "ends": "after", "ends_after": 1}))
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		require.Zero(t, w.pending(t))
		assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM booking_series WHERE id = $1 AND ended_at IS NOT NULL`, id))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsType' = 'on_date'`))
	})
}

func TestEditsThatNeedNoSplitUpdateTheJob(t *testing.T) {
	t.Run("length and end", func(t *testing.T) {
		w := newWorld(t)
		_, service, _ := w.begun(t)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 60, map[string]any{"unit": "weekly", "every": 1, "ends": "after", "ends_after": 6}))
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		require.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE length_minutes = 60 AND (recurrence ->> 'endsAfterCount')::int = 6`))
	})
	t.Run("an end before a placed visit keeps that visit", func(t *testing.T) {
		w := newWorld(t)
		_, service, first := w.begun(t)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": "weekly", "every": 1, "ends": "on_date", "ends_on": first.AddDate(0, 0, -1).Format(time.DateOnly)}))
		w.retry(t)
		require.Zero(t, w.pending(t))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE recurrence ->> 'endsOnDate' = $1`, first.Format(time.DateOnly)))
	})
	t.Run("a new rule before the first visit", func(t *testing.T) {
		w := newWorld(t)
		tomorrow, _ := testapp.Hours.BookableRange(time.Now())
		first := tomorrow.AddDate(0, 0, 30)
		_, service := w.seriesFrom(t, first)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 3}))
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		require.Zero(t, w.pending(t))
		assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM booking_series`))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))
		assert.Equal(t, 1, w.count(t, newJob, first.Format(time.DateOnly), daily))
	})
	t.Run("name only", func(t *testing.T) {
		w := newWorld(t)
		_, service, _ := w.begun(t)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": "weekly", "every": 1}))
		assert.Zero(t, w.portal(t, `SELECT count(*) FROM recurringjob_outbox WHERE step = 'series_updated'`))
		assert.Zero(t, w.portal(t, `SELECT count(*) FROM booking_series WHERE replaced_rule IS NOT NULL`))
	})
}

func TestRuleEditsThatCannotBeFollowedAreRefused(t *testing.T) {
	w := newWorld(t)
	first, last := testapp.Hours.BookableRange(time.Now())
	day := first
	for ; day.Day() != 31 && day.Before(last); day = day.AddDate(0, 0, 1) {
	}
	require.Equal(t, 31, day.Day())
	id, service := w.seriesFrom(t, day)
	assert.Equal(t, http.StatusConflict, w.setRepeat(t, service, 30, map[string]any{"unit": "monthly", "every": 1}))
	assert.Equal(t, http.StatusConflict, w.setRepeat(t, service, 30, nil), "it would stop repeating")
	assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM services WHERE id = $1 AND repeat_unit = 'weekly'`, service))
	assert.Zero(t, w.pending(t))

	require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
	assert.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, nil), "no running series, no objection")
}

// A step RecurringJob may be running right now must not have its series changed under it.
func TestASplitWaitsForARunningStep(t *testing.T) {
	w := newWorld(t)
	id, service, _ := w.begun(t)
	require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 1}))
	_, err := w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream, claimed_at) VALUES ('series_updated', $1, 'series:' || $1::bigint, now())`, id)
	require.NoError(t, err)
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	assert.EqualValues(t, 1, w.portal(t, `SELECT count(*) FROM booking_series`), "not yet")
	_, err = w.app.Pool.Exec(t.Context(), `UPDATE recurringjob_outbox SET claimed_at = now() - interval '2 minutes'`)
	require.NoError(t, err)
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	assert.EqualValues(t, 2, w.portal(t, `SELECT count(*) FROM booking_series`))
}

func TestSplitMigrationDownAndUp(t *testing.T) {
	w := newWorld(t)
	w.begun(t)
	_, err := w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream) VALUES ('series_updated', 1, 'series:1'), ('customer_updated', 1, 'customer:1')`)
	require.NoError(t, err)
	for _, dir := range []string{"down", "up"} {
		sql, err := os.ReadFile("../../../migrations/000025_series_split." + dir + ".sql")
		require.NoError(t, err)
		_, err = w.app.Pool.Exec(t.Context(), string(sql))
		require.NoError(t, err, dir)
		assert.Equal(t, 1, w.pending(t))
	}
}

// A service whose rule changed before splits existed left its running series' job on the old rule. A later edit of the
// length must not bring the new rule to that job, which would fill it with overdue visits.
func TestALengthEditLeavesTheJobsRepeatAlone(t *testing.T) {
	w := newWorld(t)
	_, service, _ := w.begun(t)
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE services SET repeat_unit = 'daily' WHERE id = $1`, service)
	require.NoError(t, err)
	_, err = w.app.RJ.Exec(t.Context(), `UPDATE jobs SET date = date - 21`)
	require.NoError(t, err)
	last := time.Now().AddDate(1, 0, 0).Format(time.DateOnly)
	require.Equal(t, http.StatusOK, w.setRepeat(t, service, 60, map[string]any{"unit": daily, "every": 1, "ends": "on_date", "ends_on": last}))
	w.retry(t)
	require.Zero(t, w.pending(t))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs WHERE length_minutes = 60 AND recurrence ->> 'frequency' = 'weekly'
		AND jsonb_array_length(recurrence -> 'weeklyDaysOfWeek') = 1 AND recurrence ->> 'endsOnDate' = $1`, last))
}
