package dto

import (
	"time"

	"clientportal/internal/model"
)

// PaymentRequest is the body for recording a payment.
type PaymentRequest struct {
	AmountCents int64 `json:"amount_cents" binding:"required,gt=0"`
	// Method is how it was paid; empty means "other". A card payment goes through /pay, which knows the card.
	Method string `json:"method" binding:"omitempty,oneof=cash check other"`
}

// PaymentResponse is a payment as returned by the API.
type PaymentResponse struct {
	ID          int64     `json:"id"`
	AmountCents int64     `json:"amount_cents"`
	PaidAt      time.Time `json:"paid_at"`
	Status      string    `json:"status"`
}

// FromPayment maps a domain payment to its response.
func FromPayment(p model.Payment) PaymentResponse {
	return PaymentResponse{ID: p.ID, AmountCents: p.AmountCents, PaidAt: p.PaidAt, Status: p.Status}
}

// BalanceResponse is the customer's account balance.
type BalanceResponse struct {
	BalanceCents int64 `json:"balance_cents"`
}
