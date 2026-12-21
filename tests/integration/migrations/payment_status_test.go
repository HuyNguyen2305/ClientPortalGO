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

func TestPaymentStatusMigration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	cust, loc := seed(t, pool)
	inv, err := insertDoc(pool, cust, loc, "invoice", "open", 85001, nil)
	require.NoError(t, err)
	insertPayment := func(status, ref string) error {
		_, err := pool.Exec(ctx, `INSERT INTO payments (billing_document_id, amount_cents, method, status, gateway_ref)
			VALUES ($1, 500, 'card', $2, NULLIF($3, ''))`, inv, status, ref)
		return err
	}

	t.Run("checks", func(t *testing.T) {
		assert.Equal(t, "23514", pgCode(t, insertPayment("lost", "")))
		require.NoError(t, insertPayment("failed", "pi_1"))
		assert.Equal(t, "23505", pgCode(t, insertPayment("failed", "pi_1")), "a failure is kept once per charge")
		require.NoError(t, insertPayment("paid", "pi_1"), "the same charge may have a paid row too")
		require.NoError(t, insertPayment("failed", ""), "an attempt with no reference is not deduplicated")
		require.NoError(t, insertPayment("failed", ""))
	})

	t.Run("down drops the failed attempts, keeps the rest, and up brings the columns back", func(t *testing.T) {
		run := func(file string) {
			t.Helper()
			sql, err := os.ReadFile("../../../migrations/" + file)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, string(sql))
			require.NoError(t, err, file)
		}
		run("000021_payment_status.down.sql")
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM payments`).Scan(&n))
		assert.Equal(t, 1, n, "only the paid row is left")
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM reports.payments`).Scan(&n))
		assert.Equal(t, 1, n)

		run("000021_payment_status.up.sql")
		var status string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM reports.payments`).Scan(&status))
		assert.Equal(t, "paid", status)
	})
}
