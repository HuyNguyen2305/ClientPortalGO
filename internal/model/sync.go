package model

import (
	"errors"
	"time"
)

// SyncStep names one change to mirror into RecurringJob_Go.
type SyncStep string

// The steps, as stored in recurringjob_outbox.
const (
	SyncBookingCreated    SyncStep = "booking_created"
	SyncSeriesCreated     SyncStep = "series_created"
	SyncSeriesUpdated     SyncStep = "series_updated"
	SyncSeriesRuleChanged SyncStep = "series_rule_changed"
	SyncSeriesEnded       SyncStep = "series_ended"
	SyncVisitSkipped      SyncStep = "visit_skipped"
	SyncEstimateCancelled SyncStep = "estimate_cancelled"
	SyncInvoicePaid       SyncStep = "invoice_paid"
	SyncInvoiceRefunded   SyncStep = "invoice_refunded"
	SyncCustomerUpdated   SyncStep = "customer_updated"
	SyncLocationUpdated   SyncStep = "location_updated"
	SyncServiceUpdated    SyncStep = "service_updated"
)

// Sync is a saved step; LocalID is the portal row it is about. VisitDate, a calendar date,
// is set for a skipped visit only.
type Sync struct {
	ID        int64
	Step      SyncStep
	LocalID   int64
	VisitDate *time.Time
	CreatedAt time.Time
}

// ErrSyncWaiting is a step that cannot be done yet and is not a failure: staff have not sent the invoice.
var ErrSyncWaiting = errors.New("waiting for staff to send the RecurringJob invoice")
