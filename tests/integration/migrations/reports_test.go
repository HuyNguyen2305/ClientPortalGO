//go:build integration

package migrations_test

import (
	"context"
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
	t.Run("customers count locations and hide contact details", func(t *testing.T) {
		var locations int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT location_count FROM reports.customers WHERE id = $1`, cust).Scan(&locations))
		assert.EqualValues(t, 1, locations)
		var contact int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'reports' AND column_name IN ('email', 'phone')`).Scan(&contact))
		assert.Zero(t, contact)
	})
	t.Run("a read-only role sees the views and nothing else", func(t *testing.T) {
		// Roles belong to the server, not the test database, so use a unique one and drop it after.
		role := "reports_ro_test"
		for _, q := range []string{
			`CREATE ROLE ` + role,
			`GRANT USAGE ON SCHEMA reports TO ` + role,
			`GRANT SELECT ON ALL TABLES IN SCHEMA reports TO ` + role,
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
		_, err = conn.Exec(ctx, `SELECT 1 FROM customers`)
		assert.Equal(t, "42501", pgCode(t, err))
	})
}
