package recurringjob_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/recurringjob"
)

func TestStaffVisitsWithoutTheAPI(t *testing.T) {
	busy, err := recurringjob.New(nil, nil, time.UTC, time.Second).StaffVisits(t.Context(), time.Now(), time.Now())
	require.NoError(t, err)
	assert.Empty(t, busy)
}

func TestHoldScheduleWithoutTheAPI(t *testing.T) {
	release, err := recurringjob.New(nil, nil, time.UTC, time.Second).HoldSchedule(t.Context()) // a nil pool: any use would panic
	require.NoError(t, err)
	release()
}

func TestStaffVisitsFailures(t *testing.T) {
	day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	one := func(start, end string) string {
		return `{"success":true,"data":[{"jobId":"a","start":"` + start + `","end":"` + end + `"}]}`
	}
	for name, answer := range map[string]http.HandlerFunc{
		"an error": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"success":false,"data":[]}`, http.StatusInternalServerError)
		},
		"not JSON":        func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"another service": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"ok"}`)) },
		"a bad time": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(one("soon", "2026-11-12T10:00:00")))
		},
		"a bad end": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(one("2026-11-12T10:00:00", ""))) },
		"ends first": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(one("2026-11-12T10:00:00", "2026-11-12T09:00:00")))
		},
		"too slow": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(answer)
			defer srv.Close()
			c := recurringjob.New(nil, nil, time.UTC, 200*time.Millisecond).WithAPI(srv.URL, "tenant_a", "k")
			_, err := c.StaffVisits(context.Background(), day, day)
			assert.Error(t, err)
		})
	}
	t.Run("down", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		_, err := recurringjob.New(nil, nil, time.UTC, time.Second).WithAPI(srv.URL, "tenant_a", "k").StaffVisits(context.Background(), day, day)
		assert.Error(t, err)
	})
}
