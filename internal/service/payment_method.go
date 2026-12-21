package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"clientportal/internal/model"
)

// PaymentGateway is the card processor (Stripe). Cards are entered in the browser, never sent here.
type PaymentGateway interface {
	// CreateCustomer must be idempotent per customerID: calling it twice returns the same id.
	CreateCustomer(ctx context.Context, customerID int64) (string, error)
	CreateSetupIntent(ctx context.Context, gatewayCustomerID string) (clientSecret string, err error)
	ListCards(ctx context.Context, gatewayCustomerID string) ([]model.Card, error)
	DetachCard(ctx context.Context, cardID string) error
	// Charge takes amountCents off the saved card at once, with no customer present, and returns the gateway's
	// reference for the charge. Idempotent per key: a retry returns the same reference.
	// A decline is model.ErrPaymentFailed; a card that needs the cardholder's confirmation (3-D Secure) is a
	// *model.ActionRequired, which is also an ErrPaymentFailed. invoiceID is kept with the charge for GetIntent.
	Charge(ctx context.Context, gatewayCustomerID, cardID string, amountCents, invoiceID int64, key string) (ref string, err error)
	// GetIntent reads the charge ref, as the gateway has it now.
	GetIntent(ctx context.Context, ref string) (model.PaymentIntent, error)
	// Refund gives back in full the charge ref that Charge returned for key. Idempotent per key.
	Refund(ctx context.Context, ref, key string) error
}

// InvoiceBooker is the invoice side of paying: *BillingDocumentService satisfies it.
type InvoiceBooker interface {
	Get(ctx context.Context, customerID int64, pt model.ParentType, id int64) (model.BillingDocument, error)
	RecordPayment(ctx context.Context, customerID, invoiceID, amountCents int64, idempotencyKey string, src model.PaymentSource) (model.BillingDocument, error)
	PaymentRecorded(ctx context.Context, customerID, invoiceID int64, key string) (bool, error)
	RecordFailedPayment(ctx context.Context, customerID, invoiceID, amountCents int64, src model.PaymentSource) error
	RefundPayment(ctx context.Context, ref string, refundedCents int64) error
}

// GatewayLinkRepository stores which gateway customer belongs to a portal customer.
type GatewayLinkRepository interface {
	StripeID(ctx context.Context, customerID int64) (string, error)
	SetStripeID(ctx context.Context, customerID int64, stripeID string) error
	// CustomerIDByStripeID is model.ErrNotFound for a Stripe customer that is not linked to anyone.
	CustomerIDByStripeID(ctx context.Context, stripeID string) (int64, error)
}

// PaymentMethodService manages a customer's saved cards.
type PaymentMethodService struct {
	links    GatewayLinkRepository
	gw       PaymentGateway
	invoices InvoiceBooker
}

// NewPaymentMethodService returns a payment method service.
func NewPaymentMethodService(links GatewayLinkRepository, gw PaymentGateway, invoices InvoiceBooker) *PaymentMethodService {
	return &PaymentMethodService{links: links, gw: gw, invoices: invoices}
}

// SetupIntent starts saving a card and returns the secret Stripe.js confirms it with.
func (s *PaymentMethodService) SetupIntent(ctx context.Context, customerID int64) (string, error) {
	gid, err := s.links.StripeID(ctx, customerID)
	if err != nil {
		return "", fmt.Errorf("setup intent: %w", err)
	}
	if gid == "" {
		if gid, err = s.gw.CreateCustomer(ctx, customerID); err != nil {
			return "", fmt.Errorf("create gateway customer: %w", err)
		}
		if err = s.links.SetStripeID(ctx, customerID, gid); err != nil {
			return "", fmt.Errorf("link gateway customer: %w", err)
		}
	}
	secret, err := s.gw.CreateSetupIntent(ctx, gid)
	if err != nil {
		return "", fmt.Errorf("create setup intent: %w", err)
	}
	return secret, nil
}

// List returns the customer's saved cards. shortcut: first 100 cards only, page through the rest when a customer needs more.
func (s *PaymentMethodService) List(ctx context.Context, customerID int64) ([]model.Card, error) {
	gid, err := s.links.StripeID(ctx, customerID)
	if err != nil {
		return nil, fmt.Errorf("list cards: %w", err)
	}
	if gid == "" {
		return []model.Card{}, nil
	}
	cards, err := s.gw.ListCards(ctx, gid)
	if err != nil {
		return nil, fmt.Errorf("list cards: %w", err)
	}
	return cards, nil
}

// ownCard returns the gateway customer id and the card when cardID is one of the customer's cards, else ErrNotFound.
func (s *PaymentMethodService) ownCard(ctx context.Context, customerID int64, cardID string) (string, model.Card, error) {
	gid, err := s.links.StripeID(ctx, customerID)
	if err != nil {
		return "", model.Card{}, fmt.Errorf("find card: %w", err)
	}
	if gid != "" {
		cards, err := s.gw.ListCards(ctx, gid)
		if err != nil {
			return "", model.Card{}, fmt.Errorf("find card: %w", err)
		}
		for _, c := range cards {
			if c.ID == cardID {
				return gid, c, nil
			}
		}
	}
	return "", model.Card{}, fmt.Errorf("find card: %w", model.ErrNotFound)
}

// Delete removes one of the customer's own cards; any other card id is not found.
func (s *PaymentMethodService) Delete(ctx context.Context, customerID int64, cardID string) error {
	if _, _, err := s.ownCard(ctx, customerID, cardID); err != nil {
		return fmt.Errorf("delete card: %w", err)
	}
	if err := s.gw.DetachCard(ctx, cardID); err != nil {
		return fmt.Errorf("detach card: %w", err)
	}
	return nil
}

// PayInvoice charges the invoice's full balance due to one of the customer's saved cards, then books
// the payment. The same key goes to the gateway and to the payment row, so a retry charges and records once.
// The amount is read before the invoice is locked, so if the invoice is paid elsewhere in between, the charge
// succeeds but booking fails; the charge is then refunded, and a failed refund is reported with its key for staff.
func (s *PaymentMethodService) PayInvoice(ctx context.Context, customerID, invoiceID int64, cardID, key string) (model.BillingDocument, error) {
	inv, err := s.invoices.Get(ctx, customerID, model.ParentInvoice, invoiceID)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("pay invoice: %w", err)
	}
	// A retry of a payment that already went through returns the invoice as it is: no second charge, no error.
	done, err := s.invoices.PaymentRecorded(ctx, customerID, invoiceID, key)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("pay invoice: %w", err)
	}
	if done {
		return inv, nil
	}
	if inv.Status != model.StatusOpen && inv.Status != model.StatusPartiallyPaid {
		return model.BillingDocument{}, fmt.Errorf("%w: invoice %d is %s and cannot be paid", model.ErrConflict, inv.Number, inv.Status)
	}
	gid, card, err := s.ownCard(ctx, customerID, cardID)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("pay invoice: %w", err)
	}
	amount := inv.BalanceDueCents()
	// The gateway's keys are account-wide, so prefix the invoice: one key reused on two invoices must not replay the first charge.
	// The amount is in the key too: after a partial payment the retry asks for less, and the gateway rejects a changed amount under one key.
	chargeKey := fmt.Sprintf("invoice-%d-%d-%s", invoiceID, amount, key)
	ref, err := s.gw.Charge(ctx, gid, cardID, amount, invoiceID, chargeKey)
	if err != nil {
		if !errors.Is(err, model.ErrPaymentFailed) {
			// A timeout may have charged the card anyway; a retry with the same key finds out, and staff can look the key up.
			slog.ErrorContext(ctx, "card charge outcome unknown", "charge_key", chargeKey, "err", err)
		}
		return model.BillingDocument{}, fmt.Errorf("charge card: %w", err)
	}
	return s.book(ctx, customerID, invoiceID, amount, key, chargeKey, ref, card)
}

// ConfirmFromEvent books a payment the gateway reports as succeeded for an invoice, when the customer did not call
// ConfirmPayment themselves. It is the same booking, under the same key, so whichever of the two comes second does nothing.
func (s *PaymentMethodService) ConfirmFromEvent(ctx context.Context, gatewayCustomerID string, invoiceID int64, intentID string) error {
	customerID, err := s.links.CustomerIDByStripeID(ctx, gatewayCustomerID)
	if err != nil {
		return fmt.Errorf("confirm payment from event: %w", err)
	}
	_, err = s.ConfirmPayment(ctx, customerID, invoiceID, intentID)
	return err
}

// FailedFromEvent keeps a card attempt the gateway reports as failed, for the customer the Stripe customer belongs to.
// The card's brand and last four digits are best effort, like in ConfirmPayment.
func (s *PaymentMethodService) FailedFromEvent(ctx context.Context, gatewayCustomerID string, invoiceID int64, intentID, cardID string, amountCents int64) error {
	customerID, err := s.links.CustomerIDByStripeID(ctx, gatewayCustomerID)
	if err != nil {
		return fmt.Errorf("record failed payment from event: %w", err)
	}
	src := model.PaymentSource{Method: model.MethodCard, GatewayRef: intentID}
	if cards, err := s.gw.ListCards(ctx, gatewayCustomerID); err == nil {
		for _, c := range cards {
			if c.ID == cardID {
				src.CardBrand, src.CardLast4 = c.Brand, c.Last4
			}
		}
	}
	return s.invoices.RecordFailedPayment(ctx, customerID, invoiceID, amountCents, src)
}

// RefundedFromEvent reopens the invoice a refunded charge paid. refundedCents is the total refunded on the charge.
func (s *PaymentMethodService) RefundedFromEvent(ctx context.Context, intentID string, refundedCents int64) error {
	return s.invoices.RefundPayment(ctx, intentID, refundedCents)
}

// book records a payment the gateway has already taken. When it cannot, the charge is refunded.
func (s *PaymentMethodService) book(ctx context.Context, customerID, invoiceID, amount int64, key, chargeKey, ref string, card model.Card) (model.BillingDocument, error) {
	doc, err := s.invoices.RecordPayment(ctx, customerID, invoiceID, amount, key,
		model.PaymentSource{Method: model.MethodCard, CardBrand: card.Brand, CardLast4: card.Last4, GatewayRef: ref})
	if err != nil {
		return model.BillingDocument{}, s.refund(ctx, chargeKey, ref, err)
	}
	return doc, nil
}

// refund gives back a charge that could not be booked and returns the error to report: cause, said with the outcome.
func (s *PaymentMethodService) refund(ctx context.Context, chargeKey, ref string, cause error) error {
	// Use a context that outlives a cancelled request: the money must go back even if the client hung up.
	if rerr := s.gw.Refund(context.WithoutCancel(ctx), ref, chargeKey); rerr != nil {
		slog.ErrorContext(ctx, "card charged, payment not booked and refund failed", "charge_key", chargeKey, "err", rerr)
		return fmt.Errorf("card charged but payment not booked and refund failed (key %s): %w", chargeKey, errors.Join(cause, rerr))
	}
	return fmt.Errorf("payment not booked, card charge refunded: %w", cause)
}

// ConfirmPayment books the payment of a charge the cardholder confirmed with their bank, after PayInvoice answered
// *model.ActionRequired. The intent must be the customer's own, made for this invoice and succeeded. The booking key
// comes from the intent, not from the caller, so however often or however concurrently it is confirmed it books once:
// a second confirm must never see a "conflict" and refund the first one's money. A charge that cannot be booked is refunded.
func (s *PaymentMethodService) ConfirmPayment(ctx context.Context, customerID, invoiceID int64, intentID string) (model.BillingDocument, error) {
	key := "confirm-" + intentID
	inv, err := s.invoices.Get(ctx, customerID, model.ParentInvoice, invoiceID)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("confirm payment: %w", err)
	}
	done, err := s.invoices.PaymentRecorded(ctx, customerID, invoiceID, key)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("confirm payment: %w", err)
	}
	if done {
		return inv, nil
	}
	intent, err := s.gw.GetIntent(ctx, intentID)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("confirm payment: %w", err)
	}
	gid, err := s.links.StripeID(ctx, customerID)
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("confirm payment: %w", err)
	}
	if gid == "" || intent.GatewayCustomer != gid || intent.InvoiceID != invoiceID {
		// Someone else's intent, or one made for another invoice: not found, whatever the reason.
		return model.BillingDocument{}, fmt.Errorf("confirm payment: %w", model.ErrNotFound)
	}
	// The card may have been removed since the charge; the money was taken all the same, so the brand is best effort.
	var card model.Card
	if cards, err := s.gw.ListCards(ctx, gid); err == nil {
		for _, c := range cards {
			if c.ID == intent.CardID {
				card = c
			}
		}
	}
	if intent.Status != "succeeded" {
		return model.BillingDocument{}, fmt.Errorf("%w: payment is %s", model.ErrPaymentFailed, intent.Status)
	}
	if intent.RefundedCents > 0 {
		return model.BillingDocument{}, fmt.Errorf("%w: this charge was already refunded, pay again", model.ErrPaymentFailed)
	}
	chargeKey := fmt.Sprintf("invoice-%d-%d-%s", invoiceID, intent.AmountCents, key)
	if inv.Status != model.StatusOpen && inv.Status != model.StatusPartiallyPaid || intent.AmountCents != inv.BalanceDueCents() {
		// Paid elsewhere, or part-paid, since the charge was made: the money was taken but does not fit the invoice.
		return model.BillingDocument{}, s.refund(ctx, chargeKey, intent.ID,
			fmt.Errorf("%w: invoice %d changed since the charge", model.ErrConflict, inv.Number))
	}
	return s.book(ctx, customerID, invoiceID, intent.AmountCents, key, chargeKey, intent.ID, card)
}
