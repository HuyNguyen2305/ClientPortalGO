package repository

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"clientportal/internal/model"
)

// AddPayment records a payment and updates the invoice's paid amount and status. An empty
// idempotencyKey stores none. An empty src.Method is "other".
// Call it inside WithTx after GetForUpdate, so concurrent payments are serialised.
func (r *BillingDocuments) AddPayment(ctx context.Context, documentID, amountCents int64, newStatus model.Status, idempotencyKey string, src model.PaymentSource) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx,
		`INSERT INTO payments (billing_document_id, amount_cents, idempotency_key, method, card_brand, card_last4, gateway_ref)
		 VALUES ($1, $2, NULLIF($3, ''), COALESCE(NULLIF($4, ''), 'other'), NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''))`,
		documentID, amountCents, idempotencyKey, src.Method, src.CardBrand, src.CardLast4, src.GatewayRef); err != nil {
		return fmt.Errorf("insert payment: %w", mapErr(err))
	}
	if _, err := r.db.Exec(ctx,
		`UPDATE billing_documents
		 SET amount_paid_cents = amount_paid_cents + $2, status = $3, updated_at = now()
		 WHERE id = $1`,
		documentID, amountCents, string(newStatus)); err != nil {
		return fmt.Errorf("apply payment: %w", mapErr(err))
	}
	return nil
}

// AddFailedPayment records a card attempt that did not go through. It changes nothing on the invoice, and a second
// report of the same charge (src.GatewayRef) is ignored.
func (r *BillingDocuments) AddFailedPayment(ctx context.Context, documentID, amountCents int64, src model.PaymentSource) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx,
		`INSERT INTO payments (billing_document_id, amount_cents, method, card_brand, card_last4, gateway_ref, status)
		 VALUES ($1, $2, 'card', NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), 'failed')
		 ON CONFLICT (billing_document_id, gateway_ref) WHERE status = 'failed' AND gateway_ref IS NOT NULL DO NOTHING`,
		documentID, amountCents, src.CardBrand, src.CardLast4, src.GatewayRef); err != nil {
		return fmt.Errorf("insert failed payment: %w", mapErr(err))
	}
	return nil
}

// PaymentByRef finds the paid or refunded payment taken under the card processor's reference, or ErrNotFound.
func (r *BillingDocuments) PaymentByRef(ctx context.Context, ref string) (model.PaymentLink, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var l model.PaymentLink
	err := r.db.QueryRow(ctx,
		`SELECT p.id, p.billing_document_id, d.customer_id, p.amount_cents, p.status
		 FROM payments p JOIN billing_documents d ON d.id = p.billing_document_id
		 WHERE p.gateway_ref = $1 AND p.status IN ('paid', 'refunded') ORDER BY p.id LIMIT 1`,
		ref).Scan(&l.PaymentID, &l.DocumentID, &l.CustomerID, &l.AmountCents, &l.Status)
	if err != nil {
		return model.PaymentLink{}, fmt.Errorf("find payment by reference: %w", mapErr(err))
	}
	return l, nil
}

// MarkPaymentRefunded marks a payment refunded and takes its amount off the invoice, which moves to newStatus.
// Call it inside WithTx after GetForUpdate.
func (r *BillingDocuments) MarkPaymentRefunded(ctx context.Context, paymentID, documentID, amountCents int64, newStatus model.Status) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.db.Exec(ctx, `UPDATE payments SET status = 'refunded', updated_at = now() WHERE id = $1`, paymentID); err != nil {
		return fmt.Errorf("mark payment refunded: %w", mapErr(err))
	}
	if _, err := r.db.Exec(ctx,
		`UPDATE billing_documents SET amount_paid_cents = amount_paid_cents - $2, status = $3, updated_at = now() WHERE id = $1`,
		documentID, amountCents, string(newStatus)); err != nil {
		return fmt.Errorf("reopen refunded invoice: %w", mapErr(err))
	}
	return nil
}

// HasPaymentKey reports whether the invoice already has a payment recorded under the key.
func (r *BillingDocuments) HasPaymentKey(ctx context.Context, documentID int64, key string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var found bool
	if err := r.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM payments WHERE billing_document_id = $1 AND idempotency_key = $2)`,
		documentID, key).Scan(&found); err != nil {
		return false, fmt.Errorf("check payment key: %w", err)
	}
	return found, nil
}

// ListPayments returns an invoice's payments, oldest first.
func (r *BillingDocuments) ListPayments(ctx context.Context, documentID int64) ([]model.Payment, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	rows, err := r.db.Query(ctx,
		`SELECT id, amount_cents, paid_at, status
		 FROM payments WHERE billing_document_id = $1 ORDER BY paid_at, id`, documentID)
	if err != nil {
		return nil, fmt.Errorf("list payments: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Payment, error) {
		var p model.Payment
		err := row.Scan(&p.ID, &p.AmountCents, &p.PaidAt, &p.Status)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("list payments: %w", err)
	}
	return out, nil
}

// Balance sums the balance due over the customer's open and partially paid invoices.
func (r *BillingDocuments) Balance(ctx context.Context, customerID int64, locationID *int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var cents int64
	err := r.db.QueryRow(ctx,
		`SELECT COALESCE(SUM(total_cents - amount_paid_cents), 0)::bigint
		 FROM billing_documents
		 WHERE customer_id = $1 AND parent_type = 'invoice' AND status IN ('open', 'partially_paid')
		   AND ($2::bigint IS NULL OR location_id = $2)`,
		customerID, locationID).Scan(&cents)
	if err != nil {
		return 0, fmt.Errorf("balance: %w", err)
	}
	return cents, nil
}
