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

func (w world) rj(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := w.app.RJ.Exec(t.Context(), query, args...)
	require.NoError(t, err)
}

// after is the date n days after the booked day.
func (w world) after(t *testing.T, n int) string {
	t.Helper()
	d, err := time.Parse(time.DateOnly, w.day)
	require.NoError(t, err)
	return d.AddDate(0, 0, n).Format(time.DateOnly)
}

// move does what RecurringJob does when staff move the only job's visit: the old day is marked rescheduled, the new day
// gets an open visit, and unpaid invoices and work orders follow.
func (w world) move(t *testing.T, from, to string) {
	t.Helper()
	w.rj(t, `INSERT INTO job_occurrences (job_id, occurrence_date, status, rescheduled_to) SELECT id, $1::date, 'rescheduled', $2::date FROM jobs
		ON CONFLICT (job_id, occurrence_date) DO UPDATE SET status = 'rescheduled', rescheduled_to = excluded.rescheduled_to`, from, to)
	w.rj(t, `INSERT INTO job_occurrences (job_id, occurrence_date, status, rescheduled_from) SELECT id, $2::date, 'confirmed', $1::date FROM jobs`, from, to)
	w.rj(t, `UPDATE customer_documents SET occurrence_date = $2::date WHERE type = 'invoice' AND occurrence_date = $1::date AND status IN ('draft', 'sent')`, from, to)
	w.rj(t, `UPDATE work_orders SET occurrence_date = $2::date WHERE occurrence_date = $1::date AND status IN ('draft', 'scheduled')`, from, to)
}

func (w world) cancel(t *testing.T, id int64) {
	t.Helper()
	rec := w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", id), w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

const visitsOn = `SELECT count(*) FROM job_occurrences WHERE occurrence_date = $1::date AND status = $2`

func TestCancellingAMovedVisitCancelsItsNewDay(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	w.draftInvoice(t)
	w.rj(t, `INSERT INTO work_orders (status, job_id, occurrence_date, job_snapshot, customer_id, location_id, service_type_id)
		SELECT 'scheduled', id, date, '{}', customer_id, location_id, service_type_id FROM jobs`)
	w.move(t, w.day, w.after(t, 2))
	w.move(t, w.after(t, 2), w.after(t, 5))

	w.cancel(t, b.ID)

	assert.Equal(t, 1, w.count(t, visitsOn, w.after(t, 5), "canceled"), "nobody turns up on the new day")
	assert.Equal(t, 1, w.count(t, visitsOn, w.day, "rescheduled"), "the history stays")
	assert.Equal(t, 1, w.count(t, visitsOn, w.after(t, 2), "rescheduled"))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'void'`))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM work_orders WHERE status = 'canceled'`))
	assert.Zero(t, w.pending(t))
}

// The cancel waits for RecurringJob's lock on the visit, and then sees the move made under it.
func TestCancellingWhileStaffMoveTheVisit(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	tx, err := w.app.RJ.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	for _, q := range []string{
		`SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':' || id::text || ':' || $1::text, 0)) FROM jobs WHERE $2::text <> ''`,
		`INSERT INTO job_occurrences (job_id, occurrence_date, status, rescheduled_to) SELECT id, $1::date, 'rescheduled', $2::date FROM jobs`,
		`INSERT INTO job_occurrences (job_id, occurrence_date, status, rescheduled_from) SELECT id, $2::date, 'unconfirmed', $1::date FROM jobs`,
	} {
		_, err := tx.Exec(t.Context(), q, w.day, w.after(t, 2))
		require.NoError(t, err)
	}
	done := make(chan int, 1)
	go func() {
		done <- w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/cancel", b.ID), w.customer, nil).Code
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting)
		return err == nil && waiting == 1
	}, 4*time.Second, 20*time.Millisecond, "the cancel waits for the move")
	require.NoError(t, tx.Commit(t.Context()))

	require.Equal(t, http.StatusOK, <-done)
	assert.Equal(t, 1, w.count(t, visitsOn, w.after(t, 2), "canceled"))
	assert.Zero(t, w.pending(t))
}

func TestPayingAndRefundingAMovedVisit(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	w.draftInvoice(t)
	w.sendInvoice(t)
	w.move(t, w.day, w.after(t, 2))
	path, id := w.invoice(t, b)

	w.pay(t, path)
	assert.Equal(t, 1, w.paid(t), "the invoice moved with the visit")
	assert.Zero(t, w.pending(t))

	w.move(t, w.after(t, 2), w.after(t, 5)) // the paid invoice stays on the day before
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE billing_documents SET status = 'open', amount_paid_cents = 0 WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = w.app.Pool.Exec(t.Context(), `INSERT INTO recurringjob_outbox (step, local_id, stream) VALUES ('invoice_refunded', $1::bigint, 'invoice:' || $1::bigint)`, id)
	require.NoError(t, err)
	w.retry(t)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE type = 'invoice' AND status = 'refunded'`))
	assert.Zero(t, w.pending(t))
}

// Staff moved a series' first visit before the portal placed it.
func TestAMovedFirstVisitOfASeries(t *testing.T) {
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	first, moved := tomorrow.Format(time.DateOnly), tomorrow.AddDate(0, 0, 2).Format(time.DateOnly)

	t.Run("is kept when the portal finds its old time taken", func(t *testing.T) {
		w := newWorld(t)
		w.seriesFrom(t, tomorrow)
		w.move(t, first, moved)
		w.day = first
		w.book(t, "09:00")
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "confirmed"))
		assert.Zero(t, w.pending(t))
	})

	t.Run("is cancelled with a series that ends before it starts", func(t *testing.T) {
		w := newWorld(t)
		id, _ := w.seriesFrom(t, tomorrow)
		w.move(t, first, moved)
		require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "canceled"))
		assert.Zero(t, w.pending(t))
	})
}

// follow runs what the timers in main run: learn the moves, then send the emails.
func (w world) follow(t *testing.T) {
	t.Helper()
	require.NoError(t, w.app.Jobs.FollowMoves(t.Context()))
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
}

func (w world) upcoming(t *testing.T) []dto.BookingResponse {
	t.Helper()
	rec := w.app.Do(t, http.MethodGet, "/api/v1/bookings", w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return testapp.Decode[dto.Page[dto.BookingResponse]](t, rec).Data
}

func long(t *testing.T, day string) string {
	t.Helper()
	d, err := time.Parse(time.DateOnly, day)
	require.NoError(t, err)
	return d.Format("Mon 2 Jan 2006")
}

func TestTheCustomerSeesAndIsToldAboutAMove(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30")
	w.follow(t)
	require.Len(t, w.upcoming(t), 1)
	assert.Nil(t, w.upcoming(t)[0].MovedFrom)
	assert.Empty(t, w.app.Mailer.Sent)

	second, third := w.after(t, 2), w.after(t, 5)
	w.move(t, w.day, second)
	w.follow(t)
	w.follow(t) // the same move is told once
	b := w.upcoming(t)[0]
	assert.Equal(t, []string{second, "09:30"}, []string{b.Date, b.Time})
	assert.Equal(t, second, b.StartsAt.Format(time.DateOnly))
	assert.Equal(t, 45*time.Minute, b.EndsAt.Sub(b.StartsAt))
	require.NotNil(t, b.MovedFrom)
	assert.Equal(t, w.day, *b.MovedFrom)
	require.Len(t, w.app.Mailer.Sent, 1)
	assert.Equal(t, "ws@example.test", w.app.Mailer.Sent[0].To)
	for _, want := range []string{"Initial Service", long(t, w.day), long(t, second), "09:30"} {
		assert.Contains(t, w.app.Mailer.Sent[0].Body, want)
	}
	assert.Equal(t, second, w.visits(t)[0].Date)
	assert.Equal(t, "confirmed", w.visits(t)[0].Status)

	w.move(t, second, third)
	w.follow(t)
	b = w.upcoming(t)[0]
	assert.Equal(t, third, b.Date)
	assert.Equal(t, w.day, *b.MovedFrom, "the day the customer booked")
	require.Len(t, w.app.Mailer.Sent, 2)
	assert.Contains(t, w.app.Mailer.Sent[1].Body, long(t, second), "moved from the day they were last told")
	assert.Contains(t, w.app.Mailer.Sent[1].Body, long(t, third))
}

func TestAMovedVisitIsUpcomingAndCancellableAfterItsOldDay(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	newDay := w.after(t, 2)
	w.move(t, w.day, newDay)
	w.follow(t)
	// Ten days pass for the old day only.
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE bookings SET starts_at = starts_at - interval '10 days', ends_at = ends_at - interval '10 days'`)
	require.NoError(t, err)
	w.rj(t, `UPDATE job_occurrences SET occurrence_date = occurrence_date - 10 WHERE status = 'rescheduled'`)
	w.rj(t, `UPDATE job_occurrences SET rescheduled_from = rescheduled_from - 10 WHERE rescheduled_from IS NOT NULL`)

	require.Len(t, w.upcoming(t), 1)
	assert.Equal(t, newDay, w.upcoming(t)[0].Date)
	w.cancel(t, b.ID)
	assert.Empty(t, w.upcoming(t))
	assert.Equal(t, 1, w.count(t, visitsOn, newDay, "canceled"))
}

func TestARecurringVisitMovedBeforeItWasPlaced(t *testing.T) {
	w := newWorld(t)
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	first, moved := tomorrow.Format(time.DateOnly), tomorrow.AddDate(0, 0, 2).Format(time.DateOnly)
	w.seriesFrom(t, tomorrow)
	w.move(t, first, moved)
	w.follow(t) // nothing is booked when the moves are read; the visit is placed after
	assert.Empty(t, w.app.Mailer.Sent)
	w.follow(t)
	require.Len(t, w.upcoming(t), 1)
	assert.Equal(t, moved, w.upcoming(t)[0].Date)
	assert.Len(t, w.app.Mailer.Sent, 1)
}

func TestAMoveDuringAnOutageIsFollowedLater(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30")
	w.move(t, w.day, w.after(t, 2))
	w.rj(t, `ALTER TABLE job_occurrences RENAME TO occurrences_down`)
	require.Error(t, w.app.Jobs.FollowMoves(t.Context()))
	assert.Equal(t, w.day, w.upcoming(t)[0].Date)
	w.rj(t, `ALTER TABLE occurrences_down RENAME TO job_occurrences`)
	w.follow(t)
	assert.Equal(t, w.after(t, 2), w.upcoming(t)[0].Date)
	assert.Len(t, w.app.Mailer.Sent, 1)
}

func TestMovesNobodyNeedsToHearAbout(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, w world, id int64){
		"cancelled in the portal": func(t *testing.T, w world, _ int64) {
			_, err := w.app.Pool.Exec(t.Context(), `UPDATE bookings SET cancelled_at = now()`)
			require.NoError(t, err)
		},
		"started in the portal": func(t *testing.T, w world, id int64) {
			require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/bookings/%d/start", id), 0, nil).Code)
		},
		"cancelled by staff on the new day": func(t *testing.T, w world, _ int64) {
			w.rj(t, `UPDATE job_occurrences SET status = 'canceled' WHERE rescheduled_from IS NOT NULL`)
		},
		"completed on the new day": func(t *testing.T, w world, _ int64) {
			w.rj(t, `UPDATE job_occurrences SET status = 'completed', completed_at = now() WHERE rescheduled_from IS NOT NULL`)
		},
		"new day in the past": func(t *testing.T, w world, _ int64) {
			_, err := w.app.Pool.Exec(t.Context(), `UPDATE bookings SET starts_at = starts_at - interval '30 days', ends_at = ends_at - interval '30 days'`)
			require.NoError(t, err)
			w.rj(t, `UPDATE job_occurrences SET occurrence_date = occurrence_date - 30, rescheduled_to = rescheduled_to - 30, rescheduled_from = rescheduled_from - 30`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			b := w.book(t, "09:30")
			w.move(t, w.day, w.after(t, 2))
			change(t, w, b.ID)
			w.follow(t)
			assert.Empty(t, w.app.Mailer.Sent)
			var moved int
			require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM bookings WHERE moved_starts_at IS NOT NULL`).Scan(&moved))
			assert.Zero(t, moved)
		})
	}
}

func (w world) slots(t *testing.T, day string) []string {
	t.Helper()
	rec := w.app.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/services/%d/slots?date=%s", w.service.ID, day), w.customer, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return testapp.Decode[dto.SlotsResponse](t, rec).Slots
}

func (w world) tryBook(t *testing.T, day, hhmm string) int {
	t.Helper()
	return w.app.Do(t, http.MethodPost, "/api/v1/bookings", w.customer, map[string]any{
		"service_id": w.service.ID, "location_id": w.location, "date": day, "time": hhmm}).Code
}

func TestFreeTimesFollowAMovedVisit(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30") // 45 minutes
	newDay := w.after(t, 2)
	assert.NotContains(t, w.slots(t, w.day), "09:30")
	w.move(t, w.day, newDay)
	w.follow(t)

	assert.Contains(t, w.slots(t, w.day), "09:30", "the old time is free")
	assert.NotContains(t, w.slots(t, newDay), "09:30")
	assert.NotContains(t, w.slots(t, newDay), "10:00", "still running")
	assert.Contains(t, w.slots(t, newDay), "10:15", "touching visits are fine")

	assert.Equal(t, http.StatusConflict, w.tryBook(t, newDay, "10:00"))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, newDay, "10:15"))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:30"))
	assert.Equal(t, http.StatusConflict, w.tryBook(t, w.day, "09:30"), "visits that were not moved never overlap")

	w.cancel(t, b.ID)
	assert.Contains(t, w.slots(t, newDay), "09:30")
}

func TestTheBookingLimitCountsAMovedVisitByItsNewDay(t *testing.T) {
	w := newWorld(t) // three upcoming bookings allowed
	w.book(t, "09:30")
	w.move(t, w.day, w.after(t, 2))
	w.follow(t)
	_, err := w.app.Pool.Exec(t.Context(), `UPDATE bookings SET starts_at = starts_at - interval '10 days', ends_at = ends_at - interval '10 days'`)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "12:00"))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "13:00"))
	assert.Equal(t, http.StatusConflict, w.tryBook(t, w.day, "14:00"))
}

func TestARecurringVisitMovedEarlyIsBookedOnItsNewDayWhenItsOldTimeIsTaken(t *testing.T) {
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	first, moved := tomorrow.Format(time.DateOnly), tomorrow.AddDate(0, 0, 2).Format(time.DateOnly)
	setup := func(t *testing.T) world {
		w := newWorld(t)
		w.seriesFrom(t, tomorrow)
		require.Equal(t, http.StatusCreated, w.tryBook(t, first, "09:00"))
		w.rj(t, `DELETE FROM jobs WHERE recurrence IS NULL`) // move acts on the only job
		w.move(t, first, moved)
		return w
	}
	check := func(t *testing.T, w world) {
		t.Helper()
		w.follow(t)
		w.follow(t)
		w.retry(t)
		up := w.upcoming(t)
		require.Len(t, up, 2)
		assert.Equal(t, []string{moved, "09:00"}, []string{up[1].Date, up[1].Time})
		require.NotNil(t, up[1].MovedFrom)
		assert.Equal(t, first, *up[1].MovedFrom)
		require.Len(t, w.app.Mailer.Sent, 1)
		assert.Equal(t, "Your visit has been moved", w.app.Mailer.Sent[0].Subject)
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "confirmed"))
		assert.Zero(t, w.pending(t))
	}

	t.Run("at once", func(t *testing.T) { check(t, setup(t)) })

	t.Run("RecurringJob down", func(t *testing.T) {
		w := setup(t)
		w.rj(t, `ALTER TABLE job_occurrences RENAME TO occurrences_down`)
		require.Error(t, w.app.Jobs.GenerateDue(t.Context()))
		assert.Len(t, w.upcoming(t), 1)
		assert.Empty(t, w.app.Mailer.Sent, "nobody is told the visit is off")
		w.rj(t, `ALTER TABLE occurrences_down RENAME TO job_occurrences`)
		check(t, w)
	})
}

func TestStaffMovingAVisitOntoATakenTimeIsLogged(t *testing.T) {
	w := newWorld(t)
	b := w.book(t, "09:30")
	newDay := w.after(t, 2)
	require.Equal(t, http.StatusCreated, w.tryBook(t, newDay, "10:00"))
	w.move(t, w.day, newDay)
	log := warnings(t)
	w.follow(t)
	assert.Equal(t, newDay, w.upcoming(t)[0].Date, "the move is shown all the same")
	assert.Contains(t, log.String(), "moved visit overlaps another booking")
	assert.Contains(t, log.String(), fmt.Sprintf("%d", b.ID))
}

func TestMovedOverlapMigrationDownAndUp(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30")
	w.move(t, w.day, w.after(t, 2))
	w.follow(t)
	run := func(dir string) error {
		sql, err := os.ReadFile("../../../migrations/000029_moved_overlap." + dir + ".sql")
		require.NoError(t, err)
		_, err = w.app.Pool.Exec(t.Context(), string(sql))
		return err
	}
	require.NoError(t, run("down"))
	require.NoError(t, run("up"))
	require.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:30"))
	require.Error(t, run("down"), "both bookings hold the old time")
	assert.Len(t, w.upcoming(t), 2, "and neither is lost")
}

// A visit staff moved before the portal placed it is stored apart from the repeat rule, so ending the rule alone would
// leave it open.
func TestASeriesThatEndsCancelsItsLaterMovedVisits(t *testing.T) {
	setup := func(t *testing.T) (w world, id, service int64, next, moved string) {
		w = newWorld(t)
		id, service, first := w.begun(t)
		next, moved = first.AddDate(0, 0, 7).Format(time.DateOnly), first.AddDate(0, 0, 9).Format(time.DateOnly)
		w.move(t, next, moved)
		return w, id, service, next, moved
	}
	end := func(t *testing.T, w world, id int64) {
		t.Helper()
		require.Equal(t, http.StatusNoContent, w.app.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/booking-series/%d", id), w.customer, nil).Code)
		assert.Zero(t, w.pending(t))
	}

	t.Run("ended by the customer", func(t *testing.T) {
		w, id, _, _, moved := setup(t)
		end(t, w, id)
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "canceled"))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM job_occurrences WHERE status = 'canceled'`), "the placed visit stays")
	})

	t.Run("moved twice", func(t *testing.T) {
		w, id, _, _, moved := setup(t)
		d, err := time.Parse(time.DateOnly, moved)
		require.NoError(t, err)
		again := d.AddDate(0, 0, 1).Format(time.DateOnly)
		w.move(t, moved, again)
		end(t, w, id)
		assert.Equal(t, 1, w.count(t, visitsOn, again, "canceled"))
	})

	t.Run("a placed visit moved past the end stays, moved twice too", func(t *testing.T) {
		w := newWorld(t)
		id, _, first := w.begun(t)
		on := func(n int) string { return first.AddDate(0, 0, n).Format(time.DateOnly) }
		w.move(t, on(0), on(2))
		w.move(t, on(2), on(4))
		end(t, w, id)
		assert.Equal(t, 1, w.count(t, visitsOn, on(4), "confirmed"))
	})

	t.Run("completed before a late sync keeps its invoice", func(t *testing.T) {
		w, id, _, _, moved := setup(t)
		w.rj(t, `UPDATE job_occurrences SET status = 'completed', completed_at = now() WHERE occurrence_date = $1::date`, moved)
		w.rj(t, `INSERT INTO customer_documents (type, status, customer_id, location_id, service_type_id, job_id, job_snapshot, occurrence_date, sent_at)
			SELECT 'invoice', 'sent', customer_id, location_id, service_type_id, id, '{}', $1::date, now() FROM jobs`, moved)
		end(t, w, id)
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "completed"))
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM customer_documents WHERE status = 'sent'`))
	})

	t.Run("split by a new repeat rule", func(t *testing.T) {
		w, _, service, _, moved := setup(t)
		require.Equal(t, http.StatusOK, w.setRepeat(t, service, 30, map[string]any{"unit": daily, "every": 7}))
		require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
		w.retry(t)
		assert.Zero(t, w.pending(t))
		assert.Equal(t, 2, w.count(t, `SELECT count(*) FROM jobs`))
		assert.Equal(t, 1, w.count(t, visitsOn, moved, "canceled"), "the new series places its own visit")
	})
}

// Staff move a visit and another customer books its new time before the ticker has followed the move.
func TestBookingFollowsStaffMovesFirst(t *testing.T) {
	w := newWorld(t)
	w.book(t, "09:30") // 45 minutes
	job, day := w.visits(t)[0].JobID, w.after(t, 2)
	w.move(t, w.day, day)
	w.staff(t, [3]string{job, day + "T09:30:00", day + "T10:15:00"}) // the portal's own job, so left to its bookings

	assert.Equal(t, http.StatusConflict, w.tryBook(t, day, "10:00"))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:30"), "the old time is free")
	var mails int
	require.NoError(t, w.app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM email_outbox WHERE subject = 'Your visit has been moved'`).Scan(&mails))
	w.follow(t)
	assert.Len(t, w.app.Mailer.Sent, 1, "the ticker does not tell the customer twice")
	assert.Equal(t, 1, mails)
}
