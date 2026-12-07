//go:build integration

package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/tests/integration/testdb"
)

func TestReportsViews(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	cust, loc := seed(t, pool)

	var svc, inv int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO services (name, duration_minutes, price_cents) VALUES ('Bi-Monthly Service', 30, 6500) RETURNING id`).Scan(&svc))
	// Two bookings: the first is done, the second is cancelled after its work order was made.
	for i, start := range []string{"09:00", "10:00"} {
		est, err := insertDoc(pool, cust, loc, "estimate", "open", int64(2001+i), nil)
		require.NoError(t, err)
		var booking int64
		require.NoError(t, pool.QueryRow(ctx,
			`INSERT INTO bookings (customer_id, location_id, service_id, estimate_id, starts_at, ends_at)
			 VALUES ($1, $2, $3, $4, ('2026-12-10 '||$5)::timestamptz, ('2026-12-10 '||$5)::timestamptz + interval '30 minutes') RETURNING id`,
			cust, loc, svc, est, start).Scan(&booking))
		status := map[int]string{0: "completed", 1: "scheduled"}[i]
		_, err = pool.Exec(ctx, `INSERT INTO work_orders (booking_id, customer_id, service_id, status) VALUES ($1, $2, $3, $4)`,
			booking, cust, svc, status)
		require.NoError(t, err)
		if i == 1 {
			_, err = pool.Exec(ctx, `UPDATE bookings SET cancelled_at = now() WHERE id = $1`, booking)
			require.NoError(t, err)
		}
	}
	var err error
	inv, err = insertDoc(pool, cust, loc, "invoice", "partially_paid", 85001, nil)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE billing_documents SET total_cents = 6500, amount_paid_cents = 4000 WHERE id = $1`, inv)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO payments (billing_document_id, amount_cents, method) VALUES ($1, 1500, 'cash')`, inv)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO payments (billing_document_id, amount_cents, method, card_brand, card_last4) VALUES ($1, 2500, 'card', 'visa', '4242')`, inv)
	require.NoError(t, err)

	t.Run("payments", func(t *testing.T) {
		var n, invoiceNo, total int64
		var card string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*), max(invoice_number), sum(amount_cents), max(card_brand || card_last4) FROM reports.payments WHERE customer_id = $1`, cust).
			Scan(&n, &invoiceNo, &total, &card))
		assert.EqualValues(t, 2, n)
		assert.EqualValues(t, 85001, invoiceNo)
		assert.EqualValues(t, 4000, total)
		assert.Equal(t, "visa4242", card)
	})
	t.Run("billing documents carry the balance due", func(t *testing.T) {
		var due int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT balance_due_cents FROM reports.billing_documents WHERE id = $1`, inv).Scan(&due))
		assert.EqualValues(t, 2500, due)
	})
	t.Run("work orders report a cancelled booking as cancelled", func(t *testing.T) {
		rows, err := pool.Query(ctx, `SELECT status, service_name FROM reports.work_orders WHERE customer_id = $1 ORDER BY starts_at`, cust)
		require.NoError(t, err)
		defer rows.Close()
		var got []string
		for rows.Next() {
			var status, name string
			require.NoError(t, rows.Scan(&status, &name))
			assert.Equal(t, "Bi-Monthly Service", name)
			got = append(got, status)
		}
		assert.Equal(t, []string{"completed", "cancelled"}, got)
	})
	t.Run("customers count locations and carry contact details", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE customers SET email = 'w@example.com', phone = '555-0100' WHERE id = $1`, cust)
		require.NoError(t, err)
		var locations int64
		var email, phone string
		require.NoError(t, pool.QueryRow(ctx, `SELECT location_count, email, phone FROM reports.customers WHERE id = $1`, cust).Scan(&locations, &email, &phone))
		assert.EqualValues(t, 1, locations)
		assert.Equal(t, []string{"w@example.com", "555-0100"}, []string{email, phone})
	})
	t.Run("locations and services", func(t *testing.T) {
		var city string
		require.NoError(t, pool.QueryRow(ctx, `SELECT city FROM reports.locations WHERE id = $1`, loc).Scan(&city))
		assert.Equal(t, "San Antonio", city)
		var name, status string
		var price int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT name, price_cents, status FROM reports.services WHERE id = $1`, svc).Scan(&name, &price, &status))
		assert.Equal(t, []any{"Bi-Monthly Service", int64(6500), "active"}, []any{name, price, status})
	})
	t.Run("series are active until ended", func(t *testing.T) {
		var series int64
		require.NoError(t, pool.QueryRow(ctx,
			`INSERT INTO booking_series (customer_id, location_id, service_id, first_starts_at, generated_through)
			 VALUES ($1, $2, $3, '2026-12-10 09:00-06', '2026-12-09') RETURNING id`, cust, loc, svc).Scan(&series))
		var status string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM reports.booking_series WHERE id = $1`, series).Scan(&status))
		assert.Equal(t, "active", status)
		_, err := pool.Exec(ctx, `UPDATE booking_series SET ended_at = now() WHERE id = $1`, series)
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM reports.booking_series WHERE id = $1`, series).Scan(&status))
		assert.Equal(t, "ended", status)
	})
	t.Run("date indexes exist", func(t *testing.T) {
		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes WHERE indexname IN ('payments_paid_at_idx', 'bookings_starts_at_idx')`).Scan(&n))
		assert.Equal(t, 2, n)
	})
	t.Run("a read-only role sees the views and nothing else", func(t *testing.T) {
		// Roles belong to the server, not the test database, so use a unique one and drop it after.
		role := "reports_ro_test"
		for _, q := range []string{
			`CREATE ROLE ` + role,
			`GRANT USAGE ON SCHEMA reports TO ` + role,
			`GRANT SELECT ON ALL TABLES IN SCHEMA reports TO ` + role,
			// as seeds/reports_role.sql does, so a view made later is readable without a new grant
			`ALTER DEFAULT PRIVILEGES IN SCHEMA reports GRANT SELECT ON TABLES TO ` + role,
			`CREATE VIEW reports.later AS SELECT 1 AS one`,
		} {
			_, err := pool.Exec(ctx, q)
			require.NoError(t, err)
		}
		t.Cleanup(func() {
			// Cleanups run last-in first-out, so this still runs before testdb closes the pool.
			_, _ = pool.Exec(context.Background(), `DROP OWNED BY `+role)
			_, _ = pool.Exec(context.Background(), `DROP ROLE IF EXISTS `+role)
		})
		conn, err := pool.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		_, err = conn.Exec(ctx, `SET ROLE `+role)
		require.NoError(t, err)
		defer func() { _, _ = conn.Exec(ctx, `RESET ROLE`) }()

		var n int
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM reports.payments`).Scan(&n))
		assert.Equal(t, 2, n)
		require.NoError(t, conn.QueryRow(ctx, `SELECT one FROM reports.later`).Scan(&n))
		_, err = conn.Exec(ctx, `SELECT 1 FROM customers`)
		assert.Equal(t, "42501", pgCode(t, err))
	})
}

func TestReportsRoleScript(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	script, err := os.ReadFile("../../../seeds/reports_role.sql")
	require.NoError(t, err)

	t.Run("refuses to run with the placeholder password", func(t *testing.T) {
		_, err := pool.Exec(ctx, strings.ReplaceAll(string(script), "reports_ro", "reports_ro_script_test"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "set a password")
	})

	t.Run("creates a role that reads reports and nothing else", func(t *testing.T) {
		// Roles belong to the server, so a throwaway name keeps the real reports_ro untouched.
		role := "reports_ro_script_test"
		sql := strings.ReplaceAll(string(script), "reports_ro", role)
		sql = strings.Replace(sql, ":= 'CHANGE_ME'", ":= 'a-test-password-1'", 1)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DROP OWNED BY `+role)
			_, _ = pool.Exec(context.Background(), `DROP ROLE IF EXISTS `+role)
		})
		_, err := pool.Exec(ctx, sql)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, sql) // a rerun is fine
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `CREATE VIEW reports.later AS SELECT 1 AS one`)
		require.NoError(t, err)

		var canLogin bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, role).Scan(&canLogin))
		assert.True(t, canLogin)

		conn, err := pool.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		_, err = conn.Exec(ctx, `SET ROLE `+role)
		require.NoError(t, err)
		defer func() { _, _ = conn.Exec(ctx, `RESET ROLE`) }()
		var n int
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM reports.payments`).Scan(&n))
		require.NoError(t, conn.QueryRow(ctx, `SELECT one FROM reports.later`).Scan(&n))
		_, err = conn.Exec(ctx, `SELECT 1 FROM customers`)
		assert.Equal(t, "42501", pgCode(t, err))
	})
}
