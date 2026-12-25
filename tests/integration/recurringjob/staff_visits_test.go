//go:build integration

package recurringjob_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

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
