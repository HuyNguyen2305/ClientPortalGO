package service

import (
	"context"
	"log/slog"
	"time"

	"clientportal/internal/model"
)

// RecurringJobSync mirrors portal bookings and payments into RecurringJob_Go. It is optional: a nil value skips it.
type RecurringJobSync interface {
	// CheckSeries reports whether a series of svc starting at first can be mirrored; BookSeries refuses it when not.
	CheckSeries(svc model.Service, first time.Time) error
	BookingCreated(ctx context.Context, b model.Booking) error
	SeriesCreated(ctx context.Context, seriesID, customerID, locationID int64, svc model.Service, first time.Time) error
	SeriesEnded(ctx context.Context, seriesID int64, today time.Time) error
	EstimateCancelled(ctx context.Context, estimateID int64) error
	InvoicePaid(ctx context.Context, invoiceID int64) error
	// InvoiceRefunded marks the visit's paid RecurringJob invoice refunded, once a portal invoice has all its money back.
	InvoiceRefunded(ctx context.Context, invoiceID int64) error
}

// VisitLister reads a customer's jobs back from RecurringJob_Go.
type VisitLister interface {
	Visits(ctx context.Context, customerID int64) ([]model.Visit, error)
}

// mirror runs one sync step after the portal transaction committed. The two databases share no transaction, so a
// failure is logged and never fails the portal action. fn gets a context that outlives the request: the portal row
// is already committed, so a client that hangs up must not skip the sync.
// shortcut: best-effort with no retry or outbox; add an outbox table if the two sides drift apart.
func mirror(ctx context.Context, sync RecurringJobSync, what string, fn func(context.Context, RecurringJobSync) error) {
	if sync == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := fn(ctx, sync); err != nil {
		slog.WarnContext(ctx, "recurringjob sync failed", "step", what, "err", err)
	}
}
