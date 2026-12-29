//go:build integration

package recurringjob_test

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/tests/integration/testapp"
)

// staff makes RecurringJob's GET /visits answer with these visits, each {job id, start, end}.
func (w world) staff(t *testing.T, visits ...[3]string) {
	t.Helper()
	w.app.RJAPI.Store(new(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/visits", r.URL.Path)
		assert.Equal(t, testapp.RJSchema, r.Header.Get("X-Tenant-Schema"))
		assert.Equal(t, "Bearer "+testapp.RJAPIKey, r.Header.Get("Authorization"))
		data := []map[string]string{}
		for _, v := range visits {
			data = append(data, map[string]string{"jobId": v[0], "start": v[1], "end": v[2]})
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"success": true, "data": data})
	})))
}

const staffJob = "00000000-0000-0000-0000-0000000000aa"

func TestStaffJobsHoldTheirTimes(t *testing.T) {
	w := newWorld(t)
	w.book(t, "12:00")
	own := w.visits(t)[0].JobID
	w.staff(t,
		[3]string{staffJob, w.day + "T09:30:00", w.day + "T10:15:00"},
		[3]string{own, w.day + "T15:00:00", w.day + "T15:45:00"}) // the portal's own job: its own calendar decides

	free := w.slots(t, w.day)
	assert.NotContains(t, free, "09:30")
	assert.NotContains(t, free, "10:00")
	assert.Contains(t, free, "10:15")
	assert.Contains(t, free, "15:00")
	assert.Equal(t, http.StatusConflict, w.tryBook(t, w.day, "10:00"))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "10:15"))

	w.app.RJAPI.Store(new(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusBadGateway) })))
	assert.Contains(t, w.slots(t, w.day), "09:00", "bookings go on while RecurringJob is down")
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:00"))
}

func TestARecurringVisitOnAStaffJobIsSkipped(t *testing.T) {
	w := newWorld(t)
	tomorrow, _ := testapp.Hours.BookableRange(time.Now())
	day := tomorrow.Format(time.DateOnly)
	w.seriesFrom(t, tomorrow) // 09:00
	w.staff(t, [3]string{staffJob, day + "T08:30:00", day + "T09:30:00"})
	require.NoError(t, w.app.Jobs.GenerateDue(t.Context()))
	assert.Empty(t, w.upcoming(t))
	require.Len(t, w.app.Mailer.Sent, 1)
	assert.Contains(t, w.app.Mailer.Sent[0].Body, long(t, day))
	w.retry(t)
	assert.Equal(t, 1, w.count(t, visitsOn, day, "canceled"), "staff see it is off")
}

// lockSchedule takes RecurringJob_Go's scheduling lock the way its LockVisits does, on a connection of its own.
func (w world) lockSchedule(t *testing.T) pgx.Tx {
	conn, err := pgx.ConnectConfig(t.Context(), w.app.RJ.Config().ConnConfig)
	if !assert.NoError(t, err) {
		return nil
	}
	tx, err := conn.Begin(t.Context())
	if assert.NoError(t, err) {
		_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('rj:visits', 0))`)
		assert.NoError(t, err)
	}
	return tx
}

func TestStaffCannotTakeATimeWhileItIsBooked(t *testing.T) {
	w := newWorld(t)
	seen := make(chan int, 1)
	w.app.RJAPI.Store(new(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		go func() { // staff create a job just after the portal asked: RecurringJob locks, then looks for clashes
			n := -1
			if tx := w.lockSchedule(t); tx != nil {
				assert.NoError(t, tx.QueryRow(t.Context(), `SELECT count(*) FROM jobs WHERE start_time = '09:30'`).Scan(&n))
				assert.NoError(t, tx.Conn().Close(t.Context()))
			}
			seen <- n
		}()
		time.Sleep(300 * time.Millisecond) // time for staff to get in, if they could
		_, _ = rw.Write([]byte(`{"success":true,"data":[]}`))
	})))
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:30"))
	assert.Equal(t, 1, <-seen, "staff wait, then see the booking's job")
}

func TestBookingWaitsForStaffAndSeesTheirJob(t *testing.T) {
	w := newWorld(t)
	w.staff(t)
	tx := w.lockSchedule(t)
	require.NotNil(t, tx)
	code := make(chan int, 1)
	go func() { code <- w.tryBook(t, w.day, "09:30") }()
	select {
	case c := <-code:
		t.Fatalf("booked (%d) while staff were saving a job", c)
	case <-time.After(500 * time.Millisecond):
	}
	w.staff(t, [3]string{staffJob, w.day + "T09:30:00", w.day + "T10:15:00"})
	require.NoError(t, tx.Conn().Close(t.Context()))
	assert.Equal(t, http.StatusConflict, <-code)
}

func TestManyBookingsOfOneTime(t *testing.T) {
	w := newWorld(t)
	w.staff(t)
	codes := make([]int, 10)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = w.tryBook(t, w.day, "09:30") })
	}
	wg.Wait()
	got := map[int]int{}
	for _, c := range codes {
		got[c]++
	}
	assert.Equal(t, map[int]int{http.StatusCreated: 1, http.StatusConflict: 9}, got)
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM jobs`))
	assert.Zero(t, w.pending(t))
}

func TestBookingGoesOnWhenTheScheduleStaysLocked(t *testing.T) {
	w := newWorld(t)
	w.staff(t)
	tx := w.lockSchedule(t)
	require.NotNil(t, tx)
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "09:30"), "after the timeout")
	require.NoError(t, tx.Conn().Close(t.Context()))

	start := time.Now()
	assert.Equal(t, http.StatusCreated, w.tryBook(t, w.day, "11:00"))
	assert.Less(t, time.Since(start), 3*time.Second, "the failed wait left nothing held")
	require.NotNil(t, w.lockSchedule(t), "and staff can go on")
	assert.Zero(t, w.pending(t))
}
