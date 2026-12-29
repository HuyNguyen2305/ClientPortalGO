package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"clientportal/internal/model"
)

// RecurringJobSync mirrors portal bookings and payments into RecurringJob_Go. It is optional: a nil value skips it.
// Every step takes a portal id, reads the portal's current state and is safe to repeat.
type RecurringJobSync interface {
	// CheckSeries reports whether a series of svc starting at first can be mirrored; BookSeries refuses it when not.
	CheckSeries(svc model.Service, first time.Time) error
	BookingCreated(ctx context.Context, bookingID int64) error
	SeriesCreated(ctx context.Context, seriesID int64) error
	// SeriesUpdated gives the series' job its service's current end and length, and leaves its repeat alone.
	SeriesUpdated(ctx context.Context, seriesID int64) error
	// SeriesRuleChanged gives the job of a series with nothing placed its service's current repeat, end and length.
	SeriesRuleChanged(ctx context.Context, seriesID int64) error
	SeriesEnded(ctx context.Context, seriesID int64) error
	// VisitSkipped cancels the series' visit on day, which the portal could not book.
	VisitSkipped(ctx context.Context, seriesID int64, day time.Time) error
	EstimateCancelled(ctx context.Context, estimateID int64) error
	// InvoicePaid is model.ErrSyncWaiting until staff have sent the visit's RecurringJob invoice.
	InvoicePaid(ctx context.Context, invoiceID int64) error
	// InvoiceRefunded marks the visit's paid RecurringJob invoice refunded, once a portal invoice has all its money back.
	InvoiceRefunded(ctx context.Context, invoiceID int64) error
	// CustomerUpdated, LocationUpdated and ServiceUpdated overwrite RecurringJob's copy with the portal's row.
	CustomerUpdated(ctx context.Context, customerID int64) error
	LocationUpdated(ctx context.Context, locationID int64) error
	ServiceUpdated(ctx context.Context, serviceID int64) error
	// MovedVisits lists the live bookings whose open visit staff moved to a day, from today on, the portal does not show.
	MovedVisits(ctx context.Context, today time.Time) ([]model.Move, error)
	// MovedDay returns the day staff moved the series' visit of day to; ok is false when it was not moved or is not open.
	MovedDay(ctx context.Context, seriesID int64, day time.Time) (to time.Time, ok bool, err error)
}

// StaffSchedule tells the times jobs that staff made in RecurringJob_Go hold.
type StaffSchedule interface {
	// StaffVisits returns the times held on the days from..to (calendar dates), leaving out the portal's own jobs.
	StaffVisits(ctx context.Context, from, to time.Time) ([]model.Interval, error)
	// HoldSchedule keeps staff from adding or moving visits until release is called.
	HoldSchedule(ctx context.Context) (release func(), err error)
}

// VisitLister reads a customer's jobs back from RecurringJob_Go.
type VisitLister interface {
	Visits(ctx context.Context, customerID int64) ([]model.Visit, error)
}

// stuckAfter is how long a failing step is retried before each failure is logged as an error.
const stuckAfter = 24 * time.Hour

// saveSync records a step inside the portal transaction it mirrors and returns the stream to deliver after the commit.
func saveSync(ctx context.Context, sync RecurringJobSync, tx BillingDocumentRepository, step model.SyncStep, id int64) (string, error) {
	if sync == nil {
		return "", nil
	}
	return tx.SaveSync(ctx, step, id)
}

// mirror delivers a stream's saved steps right after the portal transaction committed. A failure never fails the
// portal action: the step stays saved and RetrySyncs tries it again. The context outlives the request, so a client
// that hangs up does not delay the sync.
func mirror(ctx context.Context, sync RecurringJobSync, docs BillingDocumentRepository, stream string) {
	if sync == nil || stream == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := deliver(ctx, sync, docs, stream); err != nil {
		slog.WarnContext(ctx, "recurringjob sync", "stream", stream, "err", err)
	}
}

// RetrySyncs delivers every saved step that is due. Safe beside other instances: each step is claimed first.
func (s *BookingService) RetrySyncs(ctx context.Context) error {
	if s.sync == nil {
		return nil
	}
	return deliver(ctx, s.sync, s.docs, "")
}

// FollowMoves gives bookings the day staff moved their visits to in RecurringJob, and saves an email that tells the
// customer. One booking failing does not hold back the others.
func (s *BookingService) FollowMoves(ctx context.Context) error {
	if s.sync == nil {
		return nil
	}
	moves, err := s.sync.MovedVisits(ctx, s.hours.LocalDay(s.now()))
	if err != nil {
		return fmt.Errorf("follow moves: %w", err)
	}
	var errs []error
	for _, m := range moves {
		start := s.hours.SameTime(m.Day, m.BookedAt)
		err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
			customerID, service, err := tx.MoveBooking(ctx, m.BookingID, start)
			if err != nil {
				return err
			}
			return s.tellMoved(ctx, tx, m.BookingID, customerID, service, m.KnownAt, start)
		})
		if err != nil && !errors.Is(err, model.ErrNotFound) { // not found: cancelled, or done by another instance
			errs = append(errs, fmt.Errorf("follow move of booking %d: %w", m.BookingID, err))
		}
	}
	return errors.Join(errs...)
}

// tellMoved saves an email telling the customer that a booking's visit has moved, unless it has begun. Staff can move a
// visit onto a taken time, which is only logged.
func (s *BookingService) tellMoved(ctx context.Context, tx BillingDocumentRepository, id, customerID int64, service string, from, to time.Time) error {
	other, err := tx.ClashWith(ctx, id)
	if err != nil {
		return err
	}
	if other != 0 {
		slog.WarnContext(ctx, "moved visit overlaps another booking", "booking", id, "other", other, "at", to)
	}
	if !to.After(s.now()) {
		return nil
	}
	body := "Your " + service + " visit on " + from.In(s.hours.Loc).Format("Mon 2 Jan 2006") + " has been moved to " +
		to.Format("Mon 2 Jan 2006 at 15:04") + ".\n\nPlease contact us if the new day does not suit you."
	return tx.SaveEmail(ctx, customerID, "Your visit has been moved", body)
}

// deliver runs the due steps of one stream, or of all when stream is "". Only a portal database error ends it early.
func deliver(ctx context.Context, sync RecurringJobSync, docs BillingDocumentRepository, stream string) error {
	for {
		step, err := docs.ClaimSync(ctx, stream)
		if errors.Is(err, model.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := runSync(ctx, sync, step); err != nil {
			level := slog.LevelWarn
			if !errors.Is(err, model.ErrSyncWaiting) && time.Since(step.CreatedAt) > stuckAfter {
				level = slog.LevelError
			}
			slog.Log(ctx, level, "recurringjob sync not done, will retry", "step", step.Step, "id", step.LocalID,
				"since", step.CreatedAt, "err", err)
			continue
		}
		if err := docs.DeleteSync(ctx, step.ID); err != nil {
			return err
		}
	}
}

func runSync(ctx context.Context, sync RecurringJobSync, s model.Sync) error {
	switch s.Step {
	case model.SyncBookingCreated:
		return sync.BookingCreated(ctx, s.LocalID)
	case model.SyncSeriesCreated:
		return sync.SeriesCreated(ctx, s.LocalID)
	case model.SyncSeriesUpdated:
		return sync.SeriesUpdated(ctx, s.LocalID)
	case model.SyncSeriesRuleChanged:
		return sync.SeriesRuleChanged(ctx, s.LocalID)
	case model.SyncSeriesEnded:
		return sync.SeriesEnded(ctx, s.LocalID)
	case model.SyncVisitSkipped:
		return sync.VisitSkipped(ctx, s.LocalID, *s.VisitDate) // the table requires the date on this step
	case model.SyncEstimateCancelled:
		return sync.EstimateCancelled(ctx, s.LocalID)
	case model.SyncInvoicePaid:
		return sync.InvoicePaid(ctx, s.LocalID)
	case model.SyncInvoiceRefunded:
		return sync.InvoiceRefunded(ctx, s.LocalID)
	case model.SyncCustomerUpdated:
		return sync.CustomerUpdated(ctx, s.LocalID)
	case model.SyncLocationUpdated:
		return sync.LocationUpdated(ctx, s.LocalID)
	case model.SyncServiceUpdated:
		return sync.ServiceUpdated(ctx, s.LocalID)
	}
	return fmt.Errorf("unknown sync step %q", s.Step)
}
