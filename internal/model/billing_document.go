package model

import (
	"fmt"
	"slices"
	"time"
)

// ParentType distinguishes the two kinds of row in billing_documents.
type ParentType string

// Parent types.
const (
	ParentInvoice  ParentType = "invoice"
	ParentEstimate ParentType = "estimate"
)

// Status is a billing document's lifecycle state.
type Status string

// Statuses. Which ones apply depends on the parent type; see transitions.
const (
	StatusDraft         Status = "draft"
	StatusOpen          Status = "open"
	StatusPartiallyPaid Status = "partially_paid"
	StatusPaid          Status = "paid"
	StatusVoid          Status = "void"
	StatusAccepted      Status = "accepted"
	StatusDeclined      Status = "declined"
)

// transitions lists, per parent type, every status and the statuses it may move to.
// A status with no outgoing edges still appears so ValidStatus can find it.
// A partially paid invoice cannot be voided on purpose: there is no refund flow yet, so voiding
// would leave the money received unaccounted for. Add the edge together with refunds.
var transitions = map[ParentType]map[Status][]Status{
	ParentInvoice: {
		StatusDraft: {StatusOpen, StatusVoid},
		StatusOpen:  {StatusVoid, StatusPartiallyPaid, StatusPaid},
		// A second partial payment keeps the invoice partially paid; a refunded payment reopens the balance.
		StatusPartiallyPaid: {StatusPartiallyPaid, StatusPaid, StatusOpen},
		StatusPaid:          {StatusOpen, StatusPartiallyPaid},
		StatusVoid:          nil,
	},
	ParentEstimate: {
		StatusDraft:    {StatusOpen},
		StatusOpen:     {StatusAccepted, StatusDeclined},
		StatusAccepted: nil,
		StatusDeclined: nil,
	},
}

// CanTransition reports whether a document of type pt may move from one status to another.
func CanTransition(pt ParentType, from, to Status) bool {
	return slices.Contains(transitions[pt][from], to)
}

// EstimateLive reports whether an estimate can still be cancelled or billed: it is not declined.
func EstimateLive(s Status) bool {
	return s == StatusDraft || s == StatusOpen || s == StatusAccepted
}

// ValidStatus reports whether s is a status that documents of type pt can have.
func ValidStatus(pt ParentType, s Status) bool {
	_, ok := transitions[pt][s]
	return ok
}

// Item is one line on an invoice or estimate.
type Item struct {
	ID             int64
	Name           string
	Description    *string
	Quantity       int
	UnitPriceCents int64
}

// TotalCents is the line total.
func (i Item) TotalCents() int64 { return int64(i.Quantity) * i.UnitPriceCents }

// SumItems is the total of all lines.
func SumItems(items []Item) int64 {
	var sum int64
	for _, it := range items {
		sum += it.TotalCents()
	}
	return sum
}

// BillingDocument is an invoice or an estimate.
type BillingDocument struct {
	ID              int64
	ParentType      ParentType
	Number          int64
	CustomerID      int64
	Location        Location // ID always set; address fields set by reads
	Title           string
	Status          Status
	DocumentDate    time.Time
	TaxCents        int64 // the part of TotalCents that is sales tax
	TotalCents      int64
	AmountPaidCents int64
	ConvertedFromID *int64
	Items           []Item
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// BalanceDueCents is what remains to be paid.
func (d BillingDocument) BalanceDueCents() int64 { return d.TotalCents - d.AmountPaidCents }

// StatusAfterPayment is the invoice status once paidCents of totalCents has been paid.
func StatusAfterPayment(totalCents, paidCents int64) Status {
	if paidCents >= totalCents {
		return StatusPaid
	}
	return StatusPartiallyPaid
}

// Payment statuses. Only paid ones are money received; a failed attempt never counted, and a refunded payment was
// given back.
const (
	PaymentPaid     = "paid"
	PaymentFailed   = "failed"
	PaymentRefunded = "refunded"
)

// Payment is a payment against an invoice, as attempted or received.
type Payment struct {
	ID          int64
	AmountCents int64
	PaidAt      time.Time
	Status      string
}

// PaymentLink is a paid or refunded payment found by the card processor's reference, with the invoice and customer it
// belongs to.
type PaymentLink struct {
	PaymentID, DocumentID, CustomerID, AmountCents int64
	Status                                         string
}

// DocumentInput is what a caller supplies to create or replace a document.
type DocumentInput struct {
	LocationID   int64
	Title        string
	DocumentDate time.Time
	Items        []Item
}

// DocumentFilter selects one page of a customer's documents.
type DocumentFilter struct {
	CustomerID int64
	ParentType ParentType
	LocationID *int64
	Status     *Status
	After      *DocumentCursor
	Limit      int
}

// Payment methods.
const (
	MethodCash  = "cash"
	MethodCheck = "check"
	MethodCard  = "card"
	MethodOther = "other"
)

// PaymentSource is how a payment was made: its method and, for a card, the card's summary. The zero value
// means MethodOther.
type PaymentSource struct {
	Method    string
	CardBrand string
	CardLast4 string
	// GatewayRef is the card processor's id for the charge, kept so a refund can find the payment. Empty for cash.
	GatewayRef string
}

// Valid fails with ErrValidation unless the method is known and card details only come with a card.
func (p PaymentSource) Valid() error {
	switch p.Method {
	case "", MethodCash, MethodCheck, MethodOther:
		if p.CardBrand != "" || p.CardLast4 != "" {
			return fmt.Errorf("%w: card details only go with a card payment", ErrValidation)
		}
	case MethodCard:
	default:
		return fmt.Errorf("%w: unknown payment method %q", ErrValidation, p.Method)
	}
	return nil
}
