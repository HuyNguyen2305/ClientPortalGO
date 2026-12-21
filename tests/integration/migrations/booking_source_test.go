//go:build integration

package migrations_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/tests/integration/testdb"
)

func TestBookingSourceMigration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	cust, loc := seed(t, pool)
	var svc int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO services (name, duration_minutes, price_cents) VALUES ('Bi-Monthly Service', 30, 6500) RETURNING id`).Scan(&svc))
	book := func(n int64, hour, source string) error {
		est, err := insertDoc(pool, cust, loc, "estimate", "open", n, nil)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO bookings (customer_id, location_id, service_id, estimate_id, starts_at, ends_at, source)
			VALUES ($1, $2, $3, $4, ('2026-12-10 '||$5)::timestamptz, ('2026-12-10 '||$5)::timestamptz + interval '30 minutes', COALESCE(NULLIF($6, ''), 'online'))`,
			cust, loc, svc, est, hour, source)
		return err
	}

	t.Run("a booking is online unless it says otherwise, and only two sources exist", func(t *testing.T) {
		require.NoError(t, book(3001, "09:00", ""))
		require.NoError(t, book(3002, "10:00", "staff"))
		assert.Equal(t, "23514", pgCode(t, book(3003, "11:00", "phone")))
		var online, staff int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FILTER (WHERE source = 'online'), count(*) FILTER (WHERE source = 'staff') FROM bookings`).Scan(&online, &staff))
		assert.Equal(t, []int{1, 1}, []int{online, staff})
	})

	t.Run("an existing booking that never had a source is online, and down drops the column", func(t *testing.T) {
		run := func(file string) {
			t.Helper()
			sql, err := os.ReadFile("../../../migrations/" + file)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, string(sql))
			require.NoError(t, err, file)
		}
		run("000022_booking_source.down.sql")
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM bookings`).Scan(&n))
		assert.Equal(t, 2, n)
		run("000022_booking_source.up.sql")
		var online int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM bookings WHERE source = 'online'`).Scan(&online))
		assert.Equal(t, 2, online, "the rows kept through the rollback are all online")
	})
}
