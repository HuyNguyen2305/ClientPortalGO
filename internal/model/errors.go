// Package model holds the domain types and the rules that belong to them.
package model

import "errors"

// Domain errors. Services wrap them with context; the handler maps them to HTTP codes.
var (
	ErrNotFound   = errors.New("not found")
	ErrConflict   = errors.New("conflict")
	ErrValidation = errors.New("invalid request")

	ErrUnauthorized    = errors.New("unauthorized")
	ErrTooManyRequests = errors.New("too many requests")

	// ErrPaymentFailed is a card charge that did not go through: declined, or needing extra bank confirmation.
	ErrPaymentFailed = errors.New("payment failed")
)

// ActionRequired is a charge the bank wants the cardholder to confirm (3-D Secure). The browser confirms the intent
// with ClientSecret, then the payment is booked through the confirm step. It is also a model.ErrPaymentFailed.
type ActionRequired struct {
	IntentID, ClientSecret string
}

func (a *ActionRequired) Error() string {
	return "payment failed: the bank needs the cardholder to confirm it"
}

// Is makes an ActionRequired match ErrPaymentFailed, so code that only cares that the charge did not go through works unchanged.
func (a *ActionRequired) Is(target error) bool { return target == ErrPaymentFailed }

// PaymentIntent is a charge as the gateway reports it.
type PaymentIntent struct {
	ID, Status      string
	AmountCents     int64
	RefundedCents   int64  // already given back, so it must not be booked as a payment
	GatewayCustomer string // the gateway customer it was made for
	CardID          string // the saved card it was made with
	InvoiceID       int64  // from the metadata Charge set; 0 when absent
}
