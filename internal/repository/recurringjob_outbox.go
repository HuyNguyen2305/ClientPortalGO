package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"clientportal/internal/model"
)

// saveSyncSQL gives a visit's cancel the booking's own stream and an invoice step the invoice's, each gated on the job
// it needs. A document that no booking created selects nothing: RecurringJob has no visit for it.
const saveSyncSQL = `
	INSERT INTO recurringjob_outbox (step, local_id, stream, gate)
	SELECT $1::text, $2::bigint, v.stream, v.gate FROM (
		SELECT 'booking:' || $2::bigint AS stream, NULL::text AS gate WHERE $1::text = 'booking_created'
		UNION ALL
		SELECT 'series:' || $2::bigint, NULL WHERE $1::text IN ('series_created', 'series_rule_changed', 'series_ended')
		UNION ALL
		SELECT 'booking:' || b.id, 'series:' || b.series_id FROM bookings b
		WHERE $1::text = 'estimate_cancelled' AND b.estimate_id = $2::bigint
		UNION ALL
		SELECT 'invoice:' || d.id, COALESCE('series:' || b.series_id, 'booking:' || b.id)
		FROM billing_documents d JOIN bookings b ON b.estimate_id = d.converted_from_id
		WHERE $1::text IN ('invoice_paid', 'invoice_refunded') AND d.id = $2::bigint
	) v
	RETURNING stream`

// saveEditSQL is a CTE body that saves the step of an edit whose changed row is in CTE `u`, when RecurringJob has a copy
// of that row. It runs with the edit, in one statement, so neither is stored without the other. kind is the link's.
func saveEditSQL(kind string) string {
	return `INSERT INTO recurringjob_outbox (step, local_id, stream)
		SELECT '` + kind + `_updated', u.id, '` + kind + `:' || u.id
		FROM u JOIN recurringjob_links l ON l.kind = '` + kind + `' AND l.local_id = u.id`
}

// SaveSync records a step to mirror into RecurringJob and returns its stream, "" when there is nothing to mirror.
// Call it inside WithTx, with the change it mirrors.
func (r *BillingDocuments) SaveSync(ctx context.Context, step model.SyncStep, localID int64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var stream string
	err := r.db.QueryRow(ctx, saveSyncSQL, string(step), localID).Scan(&stream)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("save sync %s %d: %w", step, localID, err)
	}
	return stream, nil
}

// SaveSkippedVisit records that the series' visit on day was not booked, for RecurringJob to cancel. Call it inside
// WithTx, with the run that skipped it.
func (r *BillingDocuments) SaveSkippedVisit(ctx context.Context, seriesID int64, day time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `INSERT INTO recurringjob_outbox (step, local_id, visit_date, stream)
		VALUES ('visit_skipped', $1::bigint, $2, 'series:' || $1::bigint)`, seriesID, day); err != nil {
		return fmt.Errorf("save skipped visit of series %d: %w", seriesID, err)
	}
	return nil
}

// ClaimSync takes the next due step whose earlier steps are done, of one stream or of any when stream is "", and
// returns ErrNotFound when there is none. Claiming already books the next try (after 1, 2, 4 ... then 60 minutes),
// so a crash before DeleteSync only delays the step and other instances leave it alone meanwhile.
func (r *BillingDocuments) ClaimSync(ctx context.Context, stream string) (model.Sync, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var s model.Sync
	err := r.db.QueryRow(ctx, `
		UPDATE recurringjob_outbox SET attempts = attempts + 1, claimed_at = now(),
			next_attempt_at = now() + least(interval '1 minute' * power(2, least(attempts, 6)), interval '1 hour')
		WHERE id = (
			SELECT o.id FROM recurringjob_outbox o
			WHERE o.next_attempt_at <= now() AND ($1::text = '' OR o.stream = $1::text)
			  AND NOT EXISTS (SELECT 1 FROM recurringjob_outbox p WHERE p.stream = o.stream AND p.id < o.id)
			  AND NOT EXISTS (SELECT 1 FROM recurringjob_outbox p WHERE p.stream = o.gate AND p.step IN ('booking_created', 'series_created'))
			ORDER BY o.next_attempt_at, o.id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, step, local_id, visit_date, created_at`, stream).Scan(&s.ID, &s.Step, &s.LocalID, &s.VisitDate, &s.CreatedAt)
	if err != nil {
		return model.Sync{}, fmt.Errorf("claim sync: %w", mapErr(err))
	}
	return s, nil
}

// DeleteSync removes a step that is done.
func (r *BillingDocuments) DeleteSync(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `DELETE FROM recurringjob_outbox WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete sync %d: %w", id, err)
	}
	return nil
}
