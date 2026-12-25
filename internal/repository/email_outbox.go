package repository

import (
	"context"
	"fmt"

	"clientportal/internal/model"
)

// SaveEmail records an email to send to the customer. Call it inside WithTx, with the change it announces.
func (r *BillingDocuments) SaveEmail(ctx context.Context, customerID int64, subject, body string) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `INSERT INTO email_outbox (customer_id, subject, body) VALUES ($1, $2, $3)`,
		customerID, subject, body); err != nil {
		return fmt.Errorf("save email to customer %d: %w", customerID, err)
	}
	return nil
}

// ClaimEmail takes the next due email and returns ErrNotFound when there is none. Like ClaimSync it already books the
// next try (after 1, 2, 4 ... then 60 minutes), so a crash before DeleteEmail only delays the email and other instances
// leave it alone meanwhile.
func (r *BillingDocuments) ClaimEmail(ctx context.Context) (model.Email, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var e model.Email
	err := r.db.QueryRow(ctx, `
		UPDATE email_outbox SET attempts = attempts + 1,
			next_attempt_at = now() + least(interval '1 minute' * power(2, least(attempts, 6)), interval '1 hour')
		WHERE id = (SELECT id FROM email_outbox WHERE next_attempt_at <= now()
		            ORDER BY next_attempt_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, customer_id, subject, body, created_at`).Scan(&e.ID, &e.CustomerID, &e.Subject, &e.Body, &e.CreatedAt)
	if err != nil {
		return model.Email{}, fmt.Errorf("claim email: %w", mapErr(err))
	}
	return e, nil
}

// DeleteEmail removes an email that is sent or given up.
func (r *BillingDocuments) DeleteEmail(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `DELETE FROM email_outbox WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete email %d: %w", id, err)
	}
	return nil
}
