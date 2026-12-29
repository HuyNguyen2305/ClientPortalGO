package service

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"clientportal/internal/model"
)

// BillingDocumentRepository is the storage for invoices and estimates. Lookups are scoped
// by customer and parent type; methods taking only an ID run after such a lookup.
type BillingDocumentRepository interface {
	// WithTx runs fn in one transaction, with a repository bound to it.
	WithTx(ctx context.Context, fn func(BillingDocumentRepository) error) error
	// Create inserts the document and its items; the number comes from the type's sequence.
	Create(ctx context.Context, d model.BillingDocument) (int64, error)
	// Get returns the document with its location, without items.
	Get(ctx context.Context, customerID int64, pt model.ParentType, id int64) (model.BillingDocument, error)
	// GetForUpdate is Get with the document row locked until the transaction ends.
	GetForUpdate(ctx context.Context, customerID int64, pt model.ParentType, id int64) (model.BillingDocument, error)
	ListItems(ctx context.Context, documentID int64) ([]model.Item, error)
	// List returns documents with their locations, without items, newest first.
	List(ctx context.Context, f model.DocumentFilter) ([]model.BillingDocument, error)
	// Update replaces title, date, location, tax, total and items.
	Update(ctx context.Context, d model.BillingDocument) error
	Delete(ctx context.Context, id int64) error
	UpdateStatus(ctx context.Context, id int64, status model.Status) error
	// AddPayment records a payment and moves amount_paid_cents and status with it. An empty
	// idempotencyKey stores none. An empty src.Method is "other".
	AddPayment(ctx context.Context, documentID, amountCents int64, newStatus model.Status, idempotencyKey string, src model.PaymentSource) error
	// HasPaymentKey reports whether the invoice already has a payment recorded under the key.
	HasPaymentKey(ctx context.Context, documentID int64, key string) (bool, error)
	ListPayments(ctx context.Context, documentID int64) ([]model.Payment, error)
	// AddFailedPayment records a card attempt that did not go through, without touching the invoice. A repeat of the
	// same src.GatewayRef is ignored.
	AddFailedPayment(ctx context.Context, documentID, amountCents int64, src model.PaymentSource) error
	// PaymentByRef finds the paid or refunded payment taken under the card processor's reference, or ErrNotFound.
	PaymentByRef(ctx context.Context, ref string) (model.PaymentLink, error)
	// MarkPaymentRefunded marks the payment refunded and takes its amount off the invoice, which moves to newStatus.
	MarkPaymentRefunded(ctx context.Context, paymentID, documentID, amountCents int64, newStatus model.Status) error
	// Balance sums the balance due over the customer's open and partially paid invoices.
	Balance(ctx context.Context, customerID int64, locationID *int64) (int64, error)

	// Bookings live here because each is written in the same transaction as its estimate.

	// CreateBooking inserts a booking; an overlap with a live booking is ErrConflict.
	CreateBooking(ctx context.Context, b model.Booking) (int64, error)
	// CreateSeries inserts the series that the jobs of a recurring booking point at; no job is
	// placed yet, and generatedThrough is the date before the first one.
	CreateSeries(ctx context.Context, customerID, locationID, serviceID int64, firstStart, generatedThrough time.Time) (int64, error)
	// HasLiveSeries reports whether the customer has a series of the service that has not ended.
	HasLiveSeries(ctx context.Context, customerID, serviceID int64) (bool, error)
	// EndSeries ends the customer's running series; a missing, foreign or ended one is ErrNotFound.
	EndSeries(ctx context.Context, customerID, id int64) error
	// ListDueSeries returns the ids of running series with dates after their cursor up to through, or whose service
	// was deleted or got a new repeat rule.
	ListDueSeries(ctx context.Context, through time.Time) ([]int64, error)
	// LockSeries returns a running series and locks it until the transaction ends; one another
	// instance holds, or one that has ended, is ErrNotFound.
	LockSeries(ctx context.Context, id int64) (model.SeriesRun, error)
	// CountSeriesVisits counts the visits placed for the series, cancelled ones included.
	CountSeriesVisits(ctx context.Context, id int64) (int, error)
	// KeepSeriesRule clears the mark of a changed rule on a series that needs no split.
	KeepSeriesRule(ctx context.Context, id int64) error
	// SplitSeries moves the series' placed visits to a new, ended series and returns that one's id; the series goes on
	// from nextStart. It is ErrConflict while a RecurringJob step of the series may be running.
	SplitSeries(ctx context.Context, id int64, nextStart time.Time, priorVisits int) (int64, error)
	// AdvanceSeries moves the series cursor to through, and ends the series when done.
	AdvanceSeries(ctx context.Context, id int64, through time.Time, done bool) error
	// SeriesJobEstimate returns the customer and estimate of a booking that is a job of a series;
	// ok is false for any other booking.
	SeriesJobEstimate(ctx context.Context, bookingID int64) (customerID, estimateID int64, ok bool, err error)
	// CancelBookingForEstimate cancels the live booking that created the estimate, if any, and reports
	// whether it did; a booking whose work has started is left alone.
	CancelBookingForEstimate(ctx context.Context, estimateID int64) (bool, error)
	// WorkStarted reports whether the estimate's live booking has work that is started or finished.
	WorkStarted(ctx context.Context, estimateID int64) (bool, error)
	// LockCustomer locks the customer's row until the transaction ends, so limit checks are exact.
	LockCustomer(ctx context.Context, id int64) error
	// CountUpcomingSingles counts the customer's live single bookings (not series jobs) that end after now.
	CountUpcomingSingles(ctx context.Context, customerID int64, now time.Time) (int, error)
	// CountLiveSeries counts the customer's series that have not ended.
	CountLiveSeries(ctx context.Context, customerID int64) (int, error)
	// ClashWith returns another live booking whose visit overlaps the booking's, 0 when there is none.
	ClashWith(ctx context.Context, id int64) (int64, error)
	// BusyIntervals returns every live booking overlapping [from, to), for any customer, a moved one at its new time.
	BusyIntervals(ctx context.Context, from, to time.Time) ([]model.Interval, error)
	GetBooking(ctx context.Context, customerID, id int64) (model.Booking, error)
	// AdvanceWork moves a live booking's work order from one status to the next; notes, if given, replace the old ones.
	AdvanceWork(ctx context.Context, id int64, from, to model.WorkStatus, notes *string) error
	// MoveBooking records a live booking's start on the day staff moved it to and returns its customer and service name;
	// one that was cancelled or already has that start is ErrNotFound.
	MoveBooking(ctx context.Context, id int64, startsAt time.Time) (customerID int64, service string, err error)
	// ListWorkOrders returns the customer's work orders, newest first, as bookings carrying them.
	ListWorkOrders(ctx context.Context, f model.WorkFilter) ([]model.Booking, error)
	// HasConvertedInvoice reports whether an invoice was created from the estimate.
	HasConvertedInvoice(ctx context.Context, estimateID int64) (bool, error)
	// ListUpcoming returns the customer's live bookings that end after now, soonest first.
	ListUpcoming(ctx context.Context, customerID int64, now time.Time) ([]model.Booking, error)

	// The RecurringJob outbox lives here because a step is saved in the same transaction as the change it mirrors.

	// SaveSync records a step to mirror and returns its stream, "" when RecurringJob has no visit for it.
	SaveSync(ctx context.Context, step model.SyncStep, localID int64) (string, error)
	// SaveSkippedVisit records that the series' visit on day was not booked, for RecurringJob to cancel.
	SaveSkippedVisit(ctx context.Context, seriesID int64, day time.Time) error
	// ClaimSync takes the next due step of the stream ("" for any) and books its next try; none is ErrNotFound.
	ClaimSync(ctx context.Context, stream string) (model.Sync, error)
	// DeleteSync removes a step that is done.
	DeleteSync(ctx context.Context, id int64) error

	// The email outbox lives here for the same reason.

	// SaveEmail records an email to send to the customer.
	SaveEmail(ctx context.Context, customerID int64, subject, body string) error
	// ClaimEmail takes the next due email and books its next try; none is ErrNotFound.
	ClaimEmail(ctx context.Context) (model.Email, error)
	// DeleteEmail removes an email that is sent or given up.
	DeleteEmail(ctx context.Context, id int64) error
}

// BillingDocumentService manages invoices and estimates.
type BillingDocumentService struct {
	docs BillingDocumentRepository
	locs LocationRepository
	now  func() time.Time
	sync RecurringJobSync // nil when RecurringJob_Go is not connected
	tax  model.TaxRate
}

// WithTax adds sales tax to documents from now on and returns the service.
func (s *BillingDocumentService) WithTax(rate model.TaxRate) *BillingDocumentService {
	s.tax = rate
	return s
}

// WithRecurringJob mirrors cancelled visits and paid invoices into RecurringJob_Go through sync and returns the service.
func (s *BillingDocumentService) WithRecurringJob(sync RecurringJobSync) *BillingDocumentService {
	s.sync = sync
	return s
}

// NewBillingDocumentService returns a billing document service; now dates converted invoices.
func NewBillingDocumentService(docs BillingDocumentRepository, locs LocationRepository, now func() time.Time) *BillingDocumentService {
	return &BillingDocumentService{docs: docs, locs: locs, now: now}
}

// checkInput trims the title and confirms the location belongs to the customer.
func (s *BillingDocumentService) checkInput(ctx context.Context, customerID int64, in model.DocumentInput) (model.DocumentInput, error) {
	title, err := required("title", in.Title)
	if err != nil {
		return in, err
	}
	in.Title = title
	if _, err := s.locs.Get(ctx, customerID, in.LocationID); err != nil {
		return in, fmt.Errorf("location: %w", err)
	}
	return in, nil
}

// Create adds a draft document with its items.
func (s *BillingDocumentService) Create(ctx context.Context, customerID int64, pt model.ParentType, in model.DocumentInput) (model.BillingDocument, error) {
	in, err := s.checkInput(ctx, customerID, in)
	if err != nil {
		return model.BillingDocument{}, err
	}
	subtotal := model.SumItems(in.Items)
	tax := s.tax.On(subtotal)
	var id int64
	err = s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		var err error
		id, err = tx.Create(ctx, model.BillingDocument{
			ParentType:   pt,
			CustomerID:   customerID,
			Location:     model.Location{ID: in.LocationID},
			Title:        in.Title,
			Status:       model.StatusDraft,
			DocumentDate: in.DocumentDate,
			TaxCents:     tax,
			TotalCents:   subtotal + tax,
			Items:        in.Items,
		})
		return err
	})
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("create %s: %w", pt, err)
	}
	return s.Get(ctx, customerID, pt, id)
}

// Get returns a document with its items. The document and its items are fetched concurrently.
func (s *BillingDocumentService) Get(ctx context.Context, customerID int64, pt model.ParentType, id int64) (model.BillingDocument, error) {
	var doc model.BillingDocument
	var items []model.Item
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		doc, err = s.docs.Get(gctx, customerID, pt, id)
		return err
	})
	g.Go(func() error {
		var err error
		items, err = s.docs.ListItems(gctx, id)
		return err
	})
	if err := g.Wait(); err != nil {
		return model.BillingDocument{}, fmt.Errorf("get %s: %w", pt, err)
	}
	doc.Items = items
	return doc, nil
}

// List returns one page of documents and the cursor of the next page, nil on the last one.
func (s *BillingDocumentService) List(ctx context.Context, f model.DocumentFilter) ([]model.BillingDocument, *model.DocumentCursor, error) {
	if f.Status != nil && !model.ValidStatus(f.ParentType, *f.Status) {
		return nil, nil, fmt.Errorf("%w: unknown %s status %q", model.ErrValidation, f.ParentType, *f.Status)
	}
	limit := f.Limit
	if limit < 1 {
		return nil, nil, fmt.Errorf("%w: limit must be at least 1", model.ErrValidation)
	}
	f.Limit = limit + 1
	docs, err := s.docs.List(ctx, f)
	if err != nil {
		return nil, nil, fmt.Errorf("list %s: %w", f.ParentType, err)
	}
	if len(docs) <= limit {
		return docs, nil, nil
	}
	docs = docs[:limit]
	last := docs[limit-1]
	return docs, &model.DocumentCursor{Date: last.DocumentDate, ID: last.ID}, nil
}

// lockDraft locks the document and fails with ErrConflict unless it is a draft.
func lockDraft(ctx context.Context, tx BillingDocumentRepository, customerID int64, pt model.ParentType, id int64) (model.BillingDocument, error) {
	doc, err := tx.GetForUpdate(ctx, customerID, pt, id)
	if err != nil {
		return doc, err
	}
	if doc.Status != model.StatusDraft {
		return doc, fmt.Errorf("%w: %s %d is %s; only drafts can change", model.ErrConflict, pt, doc.Number, doc.Status)
	}
	return doc, nil
}

// Update replaces a draft's title, date, location and items.
func (s *BillingDocumentService) Update(ctx context.Context, customerID int64, pt model.ParentType, id int64, in model.DocumentInput) (model.BillingDocument, error) {
	in, err := s.checkInput(ctx, customerID, in)
	if err != nil {
		return model.BillingDocument{}, err
	}
	err = s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		doc, err := lockDraft(ctx, tx, customerID, pt, id)
		if err != nil {
			return err
		}
		doc.Location = model.Location{ID: in.LocationID}
		doc.Title, doc.DocumentDate, doc.Items = in.Title, in.DocumentDate, in.Items
		subtotal := model.SumItems(in.Items)
		if subtotal != doc.TotalCents-doc.TaxCents { // the same price keeps its tax: the customer may have accepted it
			doc.TaxCents = s.tax.On(subtotal)
		}
		doc.TotalCents = subtotal + doc.TaxCents
		return tx.Update(ctx, doc)
	})
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("update %s: %w", pt, err)
	}
	return s.Get(ctx, customerID, pt, id)
}

// Transition moves a document to status `to` when the transition table allows it.
func (s *BillingDocumentService) Transition(ctx context.Context, customerID int64, pt model.ParentType, id int64, to model.Status) (model.BillingDocument, error) {
	var stream string // set when this transition cancelled a booking
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		doc, err := tx.GetForUpdate(ctx, customerID, pt, id)
		if err != nil {
			return err
		}
		if !model.CanTransition(pt, doc.Status, to) {
			return fmt.Errorf("%w: %s %d cannot move from %s to %s", model.ErrConflict, pt, doc.Number, doc.Status, to)
		}
		// A $0 invoice could never be paid, so it would sit open until voided.
		if pt == model.ParentInvoice && to == model.StatusOpen && doc.TotalCents == 0 {
			return fmt.Errorf("%w: invoice %d has a $0 total and cannot be sent", model.ErrConflict, doc.Number)
		}
		if err := tx.UpdateStatus(ctx, id, to); err != nil {
			return err
		}
		// Declining the estimate a booking created cancels the visit and frees its slot.
		if pt == model.ParentEstimate && to == model.StatusDeclined {
			cancelled, err := tx.CancelBookingForEstimate(ctx, id)
			if err != nil {
				return err
			}
			if cancelled {
				stream, err = saveSync(ctx, s.sync, tx, model.SyncEstimateCancelled, id)
				return err
			}
			// Nothing was cancelled: either there is no booking, or staff already started the visit, which a
			// decline must not undo.
			started, err := tx.WorkStarted(ctx, id)
			if err != nil {
				return err
			}
			if started {
				return fmt.Errorf("%w: work on %s %d has already started", model.ErrConflict, pt, doc.Number)
			}
			return nil
		}
		// Voiding the invoice of a booked visit cancels the visit too and frees its slot.
		if pt == model.ParentInvoice && to == model.StatusVoid && doc.ConvertedFromID != nil {
			cancelled, err := tx.CancelBookingForEstimate(ctx, *doc.ConvertedFromID)
			if err != nil || !cancelled {
				return err
			}
			stream, err = saveSync(ctx, s.sync, tx, model.SyncEstimateCancelled, *doc.ConvertedFromID)
			return err
		}
		return nil
	})
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("%s %s: %w", to, pt, err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return s.Get(ctx, customerID, pt, id)
}

// RecordPayment applies a payment to an open or partially paid invoice. The invoice row is
// locked for the whole transaction, so two concurrent payments cannot overpay it.
// A non-empty idempotencyKey makes a retry a no-op: the invoice comes back unchanged, whatever
// amount the retry carried.
func (s *BillingDocumentService) RecordPayment(ctx context.Context, customerID, invoiceID, amountCents int64, idempotencyKey string, src model.PaymentSource) (model.BillingDocument, error) {
	if err := src.Valid(); err != nil {
		return model.BillingDocument{}, err
	}
	var stream string
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		doc, err := tx.GetForUpdate(ctx, customerID, model.ParentInvoice, invoiceID)
		if err != nil {
			return err
		}
		if idempotencyKey != "" {
			seen, err := tx.HasPaymentKey(ctx, invoiceID, idempotencyKey)
			if err != nil || seen {
				return err
			}
		}
		if amountCents > doc.BalanceDueCents() {
			return fmt.Errorf("%w: payment of %d exceeds the balance due of %d", model.ErrConflict, amountCents, doc.BalanceDueCents())
		}
		next := model.StatusAfterPayment(doc.TotalCents, doc.AmountPaidCents+amountCents)
		if !model.CanTransition(model.ParentInvoice, doc.Status, next) {
			return fmt.Errorf("%w: a %s invoice cannot take payments", model.ErrConflict, doc.Status)
		}
		if err := tx.AddPayment(ctx, invoiceID, amountCents, next, idempotencyKey, src); err != nil {
			return err
		}
		if next == model.StatusPaid {
			stream, err = saveSync(ctx, s.sync, tx, model.SyncInvoicePaid, invoiceID)
		}
		return err
	})
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("record payment: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return s.Get(ctx, customerID, model.ParentInvoice, invoiceID)
}

// RecordFailedPayment keeps a card attempt that failed, for reports. The invoice does not change.
func (s *BillingDocumentService) RecordFailedPayment(ctx context.Context, customerID, invoiceID, amountCents int64, src model.PaymentSource) error {
	if _, err := s.docs.Get(ctx, customerID, model.ParentInvoice, invoiceID); err != nil {
		return fmt.Errorf("record failed payment: %w", err)
	}
	src.Method = model.MethodCard
	if err := s.docs.AddFailedPayment(ctx, invoiceID, amountCents, src); err != nil {
		return fmt.Errorf("record failed payment: %w", err)
	}
	return nil
}

// RefundPayment marks the payment taken under ref refunded and reopens the invoice's balance by its amount, when the
// refund covers all of it (refundedCents is the total refunded on the charge). A payment that is not ours is
// ErrNotFound; a partial refund is ErrConflict, left for staff. Repeating it changes nothing.
func (s *BillingDocumentService) RefundPayment(ctx context.Context, ref string, refundedCents int64) error {
	link, err := s.docs.PaymentByRef(ctx, ref)
	if err != nil {
		return fmt.Errorf("refund payment: %w", err)
	}
	if link.Status == model.PaymentRefunded {
		return nil
	}
	if refundedCents < link.AmountCents {
		return fmt.Errorf("%w: %d of %d refunded; a partial refund is left to staff", model.ErrConflict, refundedCents, link.AmountCents)
	}
	var stream string
	err = s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		doc, err := tx.GetForUpdate(ctx, link.CustomerID, model.ParentInvoice, link.DocumentID)
		if err != nil {
			return err
		}
		again, err := tx.PaymentByRef(ctx, ref) // a concurrent event may have refunded it while we waited for the lock
		if err != nil || again.Status == model.PaymentRefunded {
			return err
		}
		next := model.StatusOpen
		if doc.AmountPaidCents-link.AmountCents > 0 {
			next = model.StatusPartiallyPaid
		}
		if !model.CanTransition(model.ParentInvoice, doc.Status, next) {
			return fmt.Errorf("%w: a %s invoice cannot take a refund", model.ErrConflict, doc.Status)
		}
		if err := tx.MarkPaymentRefunded(ctx, link.PaymentID, link.DocumentID, link.AmountCents, next); err != nil {
			return err
		}
		// RecurringJob never mirrored part payments, so an invoice still partly paid stays paid there.
		if next == model.StatusOpen {
			stream, err = saveSync(ctx, s.sync, tx, model.SyncInvoiceRefunded, link.DocumentID)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("refund payment: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return nil
}

// PaymentRecorded reports whether one of the customer's invoices already has a payment under the key.
func (s *BillingDocumentService) PaymentRecorded(ctx context.Context, customerID, invoiceID int64, key string) (bool, error) {
	if _, err := s.docs.Get(ctx, customerID, model.ParentInvoice, invoiceID); err != nil {
		return false, fmt.Errorf("payment recorded: %w", err)
	}
	seen, err := s.docs.HasPaymentKey(ctx, invoiceID, key)
	if err != nil {
		return false, fmt.Errorf("payment recorded: %w", err)
	}
	return seen, nil
}

// ListPayments returns the payments on one of the customer's invoices.
func (s *BillingDocumentService) ListPayments(ctx context.Context, customerID, invoiceID int64) ([]model.Payment, error) {
	if _, err := s.docs.Get(ctx, customerID, model.ParentInvoice, invoiceID); err != nil {
		return nil, fmt.Errorf("list payments: %w", err)
	}
	ps, err := s.docs.ListPayments(ctx, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("list payments: %w", err)
	}
	return ps, nil
}

// Balance is what the customer owes, optionally for one location.
func (s *BillingDocumentService) Balance(ctx context.Context, customerID int64, locationID *int64) (int64, error) {
	b, err := s.docs.Balance(ctx, customerID, locationID)
	if err != nil {
		return 0, fmt.Errorf("balance: %w", err)
	}
	return b, nil
}

// Convert turns an accepted estimate into a new draft invoice with the same title, location
// and items, dated today. An estimate converts once; a second attempt is ErrConflict.
func (s *BillingDocumentService) Convert(ctx context.Context, customerID, estimateID int64) (model.BillingDocument, error) {
	var invoiceID int64
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		est, err := tx.GetForUpdate(ctx, customerID, model.ParentEstimate, estimateID)
		if err != nil {
			return err
		}
		if est.Status != model.StatusAccepted {
			return fmt.Errorf("%w: estimate %d is %s; only accepted estimates convert", model.ErrConflict, est.Number, est.Status)
		}
		invoiceID, err = convertEstimate(ctx, tx, est, s.now())
		return err
	})
	if err != nil {
		return model.BillingDocument{}, fmt.Errorf("convert estimate: %w", err)
	}
	return s.Get(ctx, customerID, model.ParentInvoice, invoiceID)
}

// convertEstimate creates the draft invoice for a locked, accepted estimate, dated now's calendar
// day (the app's clock is business-local), not the UTC one.
func convertEstimate(ctx context.Context, tx BillingDocumentRepository, est model.BillingDocument, now time.Time) (int64, error) {
	items, err := tx.ListItems(ctx, est.ID)
	if err != nil {
		return 0, err
	}
	for i := range items {
		items[i].ID = 0
	}
	return tx.Create(ctx, model.BillingDocument{
		ParentType:      model.ParentInvoice,
		CustomerID:      est.CustomerID,
		Location:        model.Location{ID: est.Location.ID},
		Title:           est.Title,
		Status:          model.StatusDraft,
		DocumentDate:    time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC),
		TaxCents:        est.TaxCents, // not the current rate: the customer accepted this price
		TotalCents:      model.SumItems(items) + est.TaxCents,
		ConvertedFromID: &est.ID,
		Items:           items,
	})
}

// Delete removes a draft.
func (s *BillingDocumentService) Delete(ctx context.Context, customerID int64, pt model.ParentType, id int64) error {
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		if _, err := lockDraft(ctx, tx, customerID, pt, id); err != nil {
			return err
		}
		return tx.Delete(ctx, id)
	})
	if err != nil {
		return fmt.Errorf("delete %s: %w", pt, err)
	}
	return nil
}
