package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"clientportal/internal/model"
)

// BookingService lets a customer pick a day and time and book a service. Booking creates an
// open estimate, so the estimate and invoice flow takes over from there.
type BookingService struct {
	docs     BillingDocumentRepository
	locs     LocationRepository
	services ServiceRepository
	people   CustomerRepository // finds the address that skipped-job emails go to
	mailer   Mailer
	hours    model.Hours
	maxLive  int // upcoming live single bookings, and running series, one customer may hold
	now      func() time.Time
	sync     RecurringJobSync // nil when RecurringJob_Go is not connected
	staff    StaffSchedule    // nil when RecurringJob_Go is not connected
	tax      model.TaxRate
}

// WithTax adds sales tax to the estimates of jobs booked from now on and returns the service.
func (s *BookingService) WithTax(rate model.TaxRate) *BookingService {
	s.tax = rate
	return s
}

// NewBookingService returns a booking service; a customer may hold at most maxLive upcoming bookings and
// maxLive running series. A recurring job that cannot be placed is emailed to the customer through mailer.
func NewBookingService(docs BillingDocumentRepository, locs LocationRepository, services ServiceRepository,
	people CustomerRepository, mailer Mailer, hours model.Hours, maxLive int, now func() time.Time) *BookingService {
	return &BookingService{docs: docs, locs: locs, services: services, people: people, mailer: mailer,
		hours: hours, maxLive: maxLive, now: now}
}

// WithRecurringJob mirrors bookings into RecurringJob_Go through sync and returns the service.
func (s *BookingService) WithRecurringJob(sync RecurringJobSync) *BookingService {
	s.sync = sync
	return s
}

// WithStaffSchedule keeps the times staff jobs hold from being offered or booked, and returns the service.
func (s *BookingService) WithStaffSchedule(staff StaffSchedule) *BookingService {
	s.staff = staff
	return s
}

// staffBusy returns the times staff jobs hold on the days from..to. When RecurringJob cannot tell, the portal goes by
// its own bookings: a possible clash is better than taking no bookings at all.
func (s *BookingService) staffBusy(ctx context.Context, from, to time.Time) []model.Interval {
	if s.staff == nil {
		return nil
	}
	busy, err := s.staff.StaffVisits(ctx, from, to)
	if err != nil {
		slog.WarnContext(ctx, "staff jobs unknown, going by the portal's own bookings", "err", err)
		return nil
	}
	return busy
}

// holdSchedule keeps staff from taking a time while it is being booked. When RecurringJob cannot be held the booking
// goes on, like in staffBusy, and held is false.
func (s *BookingService) holdSchedule(ctx context.Context) (release func(), held bool) {
	if s.staff == nil {
		return func() {}, false
	}
	release, err := s.staff.HoldSchedule(ctx)
	if err != nil {
		slog.WarnContext(ctx, "staff schedule not held, a staff job could take the same time", "err", err)
		return func() {}, false
	}
	return release, true
}

// overlapsAny reports whether a visit from start to end overlaps one of busy; touching is fine.
func overlapsAny(busy []model.Interval, start, end time.Time) bool {
	return slices.ContainsFunc(busy, func(iv model.Interval) bool { return iv.Start.Before(end) && start.Before(iv.End) })
}

// Location is the business timezone; responses show booked times in it.
func (s *BookingService) Location() *time.Location { return s.hours.Loc }

// Days returns a page of up to seven bookable dates from `from` ("" means tomorrow).
func (s *BookingService) Days(from string) (days []time.Time, prev, next *time.Time, err error) {
	now := s.now()
	start, _ := s.hours.BookableRange(now)
	if from != "" {
		if start, err = model.ParseDate(from); err != nil {
			return nil, nil, nil, err
		}
	}
	return s.hours.Days(now, start)
}

// bookable returns the service when customers can book it; an archived one is not found.
func (s *BookingService) bookable(ctx context.Context, id int64) (model.Service, error) {
	svc, err := s.services.Get(ctx, id)
	if err != nil {
		return model.Service{}, err
	}
	if svc.Status != model.ServiceActive {
		return model.Service{}, fmt.Errorf("service %d: %w", id, model.ErrNotFound)
	}
	return svc, nil
}

// Slots returns the free start times for a service on a date.
func (s *BookingService) Slots(ctx context.Context, serviceID int64, date string) (time.Time, []string, error) {
	day, err := model.ParseDate(date)
	if err != nil {
		return time.Time{}, nil, err
	}
	if err := s.hours.CheckBookable(s.now(), day); err != nil {
		return time.Time{}, nil, err
	}
	svc, err := s.bookable(ctx, serviceID)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("slots: %w", err)
	}
	from, to := s.hours.DayBounds(day)
	busy, err := s.docs.BusyIntervals(ctx, from, to)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("slots: %w", err)
	}
	return day, s.hours.FreeSlots(day, svc.DurationMinutes, append(busy, s.staffBusy(ctx, day, day)...)), nil
}

// Book creates the open estimate and the booking in one transaction. A slot taken meanwhile comes back as ErrConflict.
func (s *BookingService) Book(ctx context.Context, customerID int64, in model.BookingInput) (model.Booking, error) {
	svc, err := s.bookable(ctx, in.ServiceID)
	if err != nil {
		return model.Booking{}, fmt.Errorf("book: %w", err)
	}
	if svc.Recurrence.Repeats() {
		return model.Booking{}, fmt.Errorf("%w: service %d repeats; book it with /booking-series", model.ErrValidation, svc.ID)
	}
	start, err := s.hours.ParseSlot(s.now(), in.Date, in.Time, svc.DurationMinutes)
	if err != nil {
		return model.Booking{}, err
	}
	if _, err := s.locs.Get(ctx, customerID, in.LocationID); err != nil {
		return model.Booking{}, fmt.Errorf("book: location: %w", err)
	}
	day, err := model.ParseDate(in.Date)
	if err != nil {
		return model.Booking{}, err
	}

	// Held until mirror has given RecurringJob the booking: from then on RecurringJob refuses the time to staff itself.
	release, held := s.holdSchedule(ctx)
	defer release()
	if held {
		// A visit staff just moved holds its new time only once the portal knows; waiting for the ticker leaves it open.
		if err := s.FollowMoves(ctx); err != nil {
			slog.WarnContext(ctx, "staff moves unknown, a moved visit could have this time", "err", err)
		}
	}
	if overlapsAny(s.staffBusy(ctx, day, day), start, start.Add(time.Duration(svc.DurationMinutes)*time.Minute)) {
		return model.Booking{}, fmt.Errorf("book: %w: that time slot is no longer available", model.ErrConflict)
	}

	var id int64
	var stream string
	err = s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		// The customer lock makes the cap exact: a second request waits here and then sees the first booking.
		if err := tx.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		// Series jobs do not count: a series has its own cap.
		single, err := tx.CountUpcomingSingles(ctx, customerID, s.now())
		if err != nil {
			return err
		}
		if single >= s.maxLive {
			return fmt.Errorf("%w: you already have %d upcoming bookings; cancel one first", model.ErrConflict, single)
		}
		if id, err = s.createJob(ctx, tx, svc, customerID, in.LocationID, day, start, nil, nil); err != nil {
			return err
		}
		stream, err = saveSync(ctx, s.sync, tx, model.SyncBookingCreated, id)
		return err
	})
	if err != nil {
		return model.Booking{}, fmt.Errorf("book: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return s.Get(ctx, customerID, id)
}

// createJob writes one estimate and the booking that points at it, copying the template's items. moved is the start on
// the day staff already moved the visit to, nil when they did not.
func (s *BookingService) createJob(ctx context.Context, tx BillingDocumentRepository, svc model.Service,
	customerID, locationID int64, day, start time.Time, moved *time.Time, seriesID *int64) (int64, error) {
	items := svc.EstimateItems()
	subtotal := model.SumItems(items)
	tax := s.tax.On(subtotal)
	// The customer's confirmation is the request, so the estimate starts open unless the template says draft.
	status := model.StatusOpen
	if !svc.SetConfirmed {
		status = model.StatusDraft
	}
	estimateID, err := tx.Create(ctx, model.BillingDocument{
		ParentType:   model.ParentEstimate,
		CustomerID:   customerID,
		Location:     model.Location{ID: locationID},
		Title:        svc.Name,
		Status:       status,
		DocumentDate: day,
		TaxCents:     tax,
		TotalCents:   subtotal + tax,
		Items:        items,
	})
	if err != nil {
		return 0, err
	}
	return tx.CreateBooking(ctx, model.Booking{
		CustomerID:    customerID,
		Service:       model.Service{ID: svc.ID},
		Location:      model.Location{ID: locationID},
		Estimate:      model.BillingDocument{ID: estimateID},
		StartsAt:      start,
		EndsAt:        start.Add(time.Duration(svc.DurationMinutes) * time.Minute),
		SeriesID:      seriesID,
		MovedStartsAt: moved,
	})
}

// BookSeries books a recurring template: it records the series and returns its id. No job exists
// yet; GenerateDue places each one, with its estimate, shortly before its date.
func (s *BookingService) BookSeries(ctx context.Context, customerID int64, in model.BookingInput) (int64, error) {
	svc, err := s.bookable(ctx, in.ServiceID)
	if err != nil {
		return 0, fmt.Errorf("book series: %w", err)
	}
	if !svc.Recurrence.Repeats() {
		return 0, fmt.Errorf("%w: service %d does not repeat; book it with /bookings", model.ErrValidation, svc.ID)
	}
	first, err := s.hours.ParseSlot(s.now(), in.Date, in.Time, svc.DurationMinutes)
	if err != nil {
		return 0, err
	}
	if _, err := s.locs.Get(ctx, customerID, in.LocationID); err != nil {
		return 0, fmt.Errorf("book series: location: %w", err)
	}
	firstDay := s.hours.LocalDay(first)
	if len(svc.Recurrence.Days(firstDay, firstDay)) == 0 { // the series ended before the chosen first date
		return 0, fmt.Errorf("%w: the series ends before %s", model.ErrValidation, in.Date)
	}
	if s.sync != nil { // a series RecurringJob cannot repeat exactly would be booked here and never reach staff
		if err := s.sync.CheckSeries(svc, first); err != nil {
			return 0, fmt.Errorf("%w: %w", model.ErrValidation, err)
		}
	}
	var id int64
	var stream string
	err = s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		// The customer lock makes both checks exact: a double request waits here and then sees the first series.
		if err := tx.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		live, err := tx.HasLiveSeries(ctx, customerID, svc.ID)
		if err != nil {
			return err
		}
		if live {
			return fmt.Errorf("%w: you already have a running series of service %d", model.ErrConflict, svc.ID)
		}
		// A series holds a slot every period, so one customer's series are capped like their single bookings.
		running, err := tx.CountLiveSeries(ctx, customerID)
		if err != nil {
			return err
		}
		if running >= s.maxLive {
			return fmt.Errorf("%w: you already have %d running series; end one first", model.ErrConflict, running)
		}
		if id, err = tx.CreateSeries(ctx, customerID, in.LocationID, svc.ID, first, firstDay.AddDate(0, 0, -1)); err != nil {
			return err
		}
		stream, err = saveSync(ctx, s.sync, tx, model.SyncSeriesCreated, id)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("book series: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return id, nil
}

// EndSeries stops one of the customer's series from placing more jobs. Jobs already placed stay;
// cancel them one by one.
func (s *BookingService) EndSeries(ctx context.Context, customerID, id int64) error {
	var stream string
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		err := tx.EndSeries(ctx, customerID, id)
		if err != nil {
			return err
		}
		stream, err = saveSync(ctx, s.sync, tx, model.SyncSeriesEnded, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("end series: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return nil
}

// GenerateDue places the jobs of every running series whose date falls within the lead time: for
// each, an estimate and a booking with its work order, the same as a single booking. One series
// failing does not hold back the others. Then it sends the emails that are due, those of earlier runs included.
func (s *BookingService) GenerateDue(ctx context.Context) error {
	now := s.now()
	through := s.hours.DueThrough(now)
	ids, err := s.docs.ListDueSeries(ctx, through)
	if err != nil {
		return fmt.Errorf("generate jobs: %w", err)
	}
	var staff []model.Interval
	if len(ids) > 0 { // asked once for all of them, outside their transactions
		staff = s.staffBusy(ctx, s.hours.LocalDay(now), through)
	}
	var errs []error
	for _, id := range ids {
		if err := s.generate(ctx, id, now, through, staff); err != nil {
			errs = append(errs, fmt.Errorf("series %d: %w", id, err))
		}
	}
	errs = append(errs, s.sendEmails(ctx))
	return errors.Join(errs...)
}

// generate places one series' due jobs in one transaction and moves its cursor to `through`.
// A date whose slot another booking or a staff job holds, or whose time has already passed, is skipped and logged.
// shortcut: Days recounts from the first date on every run, fine for years of daily jobs; keep the
// next date on the series if that ever shows up in the profile.
func (s *BookingService) generate(ctx context.Context, id int64, now, through time.Time, staff []model.Interval) error {
	var errSplitLater error
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		var missed []time.Time // dates whose slot another booking holds
		run, err := tx.LockSeries(ctx, id)
		if errors.Is(err, model.ErrNotFound) { // another instance has it, or it ended meanwhile
			return nil
		}
		if err != nil {
			return err
		}
		svc, err := s.services.Get(ctx, run.ServiceID)
		if errors.Is(err, model.ErrNotFound) { // the template was deleted (its row stays), which ends the series
			return s.finishSeries(ctx, tx, id, through)
		}
		if err != nil {
			return err
		}
		rule := svc.Recurrence
		if run.RuleChanged {
			var used bool
			if run, used, err = s.followNewRule(ctx, tx, run, rule); errors.Is(err, model.ErrConflict) {
				errSplitLater = err
			}
			if err != nil {
				return err
			}
			if used {
				return s.finishSeries(ctx, tx, id, through)
			}
		}
		if rule.EndsKind == model.EndsAfter {
			if rule.EndsAfter -= run.PriorVisits; rule.EndsAfter < 1 { // the visits before the split used it up
				return s.finishSeries(ctx, tx, id, through)
			}
		}
		firstDay := s.hours.LocalDay(run.FirstStart)
		var due []time.Time
		for _, d := range rule.Days(firstDay, through) {
			if d.After(run.GeneratedThrough) {
				due = append(due, d)
			}
		}
		if len(due) > 0 {
			from, _ := s.hours.DayBounds(due[0])
			_, to := s.hours.DayBounds(due[len(due)-1])
			busy, err := tx.BusyIntervals(ctx, from, to)
			if err != nil {
				return err
			}
			length := time.Duration(svc.DurationMinutes) * time.Minute
			for _, d := range due {
				start := s.hours.SameTime(d, run.FirstStart)
				taken := overlapsAny(busy, start, start.Add(length)) || overlapsAny(staff, start, start.Add(length))
				if taken && s.sync != nil { // staff may have moved this visit out of the way before it was placed
					day, ok, err := s.sync.MovedDay(ctx, id, d)
					if err != nil {
						return err
					}
					if ok {
						moved := s.hours.SameTime(day, run.FirstStart)
						booking, err := s.createJob(ctx, tx, svc, run.CustomerID, run.LocationID, d, start, &moved, &id)
						if err != nil {
							return err
						}
						if err := s.tellMoved(ctx, tx, booking, run.CustomerID, svc.Name, start, moved); err != nil {
							return err
						}
						continue
					}
				}
				if taken || !start.After(now) {
					slog.WarnContext(ctx, "recurring job skipped", "series", id, "date", d.Format(time.DateOnly), "slot_taken", taken)
					if taken {
						missed = append(missed, d)
						if s.sync != nil { // saved only, for RetrySyncs
							if err := tx.SaveSkippedVisit(ctx, id, d); err != nil {
								return err
							}
						}
					}
					continue
				}
				if _, err := s.createJob(ctx, tx, svc, run.CustomerID, run.LocationID, d, start, nil, &id); err != nil {
					return err
				}
			}
		}
		if len(missed) > 0 {
			if err := saveMissed(ctx, tx, run.CustomerID, svc.Name, missed); err != nil {
				return err
			}
		}
		// A rule with an end that the cursor has reached ends the series.
		done := false
		if rule.Repeats() && rule.EndsKind != model.EndsNever {
			all := rule.Days(firstDay, time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC))
			done = len(all) == 0 || !all[len(all)-1].After(through)
		}
		return tx.AdvanceSeries(ctx, id, through, done)
	})
	if errSplitLater != nil { // rolled back; the next run tries again
		slog.InfoContext(ctx, "series split waits", "series", id, "err", errSplitLater)
		return nil
	}
	return err
}

// finishSeries ends a series for a reason RecurringJob does not know. The step is only saved: RetrySyncs sends it, so a
// slow RecurringJob cannot hold up placing jobs.
func (s *BookingService) finishSeries(ctx context.Context, tx BillingDocumentRepository, id int64, through time.Time) error {
	if err := tx.AdvanceSeries(ctx, id, through, true); err != nil {
		return err
	}
	_, err := saveSync(ctx, s.sync, tx, model.SyncSeriesEnded, id)
	return err
}

// followNewRule moves a locked series to its service's new repeat rule and returns it as it goes on. RecurringJob works
// out past visits from the rule too, so a series that has begun is split: its visits stay behind with the old rule, and
// it starts again at its next visit. One with nothing placed yet only gets its job updated. used is true when the new
// rule ends before a next visit: nothing is changed then, and the series is for the caller to end.
func (s *BookingService) followNewRule(ctx context.Context, tx BillingDocumentRepository, run model.SeriesRun, rule model.Recurrence) (out model.SeriesRun, used bool, err error) {
	firstDay := s.hours.LocalDay(run.FirstStart)
	if run.GeneratedThrough.Before(firstDay) {
		if err := tx.KeepSeriesRule(ctx, run.ID); err != nil {
			return run, false, err
		}
		_, err := saveSync(ctx, s.sync, tx, model.SyncSeriesRuleChanged, run.ID)
		return run, false, err
	}
	visits, err := tx.CountSeriesVisits(ctx, run.ID)
	if err != nil {
		return run, false, err
	}
	next, ok := rule.Next(firstDay, run.GeneratedThrough)
	prior := run.PriorVisits + visits
	if !ok || (rule.EndsKind == model.EndsOnDate && next.After(*rule.EndsOn)) || (rule.EndsKind == model.EndsAfter && prior >= rule.EndsAfter) {
		return run, true, nil
	}
	start := s.hours.SameTime(next, run.FirstStart)
	old, err := tx.SplitSeries(ctx, run.ID, start, prior)
	if err != nil {
		return run, false, err
	}
	run.FirstStart, run.PriorVisits = start, prior
	if _, err := saveSync(ctx, s.sync, tx, model.SyncSeriesEnded, old); err != nil {
		return run, false, err
	}
	_, err = saveSync(ctx, s.sync, tx, model.SyncSeriesCreated, run.ID)
	return run, false, err
}

// saveMissed saves an email telling the customer that these dates of their recurring service could not be booked
// because the time was taken.
func saveMissed(ctx context.Context, tx BillingDocumentRepository, customerID int64, name string, dates []time.Time) error {
	lines := make([]string, len(dates))
	for i, d := range dates {
		lines[i] = d.Format("Mon 2 Jan 2006")
	}
	body := "We could not book these dates of your recurring " + name + " because the time was already taken:\n\n" +
		strings.Join(lines, "\n") + "\n\nYour other visits are unchanged. Please contact us to arrange another time."
	return tx.SaveEmail(ctx, customerID, "A recurring visit could not be booked", body)
}

// emailGiveUp is how long a failing email is retried before it is dropped.
const emailGiveUp = 3 * 24 * time.Hour

// sendEmails sends every saved email that is due. A failed one stays saved for a later run; only a database error on
// the outbox itself ends it early. An email can arrive twice when the portal stops between sending and deleting it.
// shortcut: one at a time in the job run, so a hanging provider delays the next run; give it its own timer if that shows.
func (s *BookingService) sendEmails(ctx context.Context) error {
	for {
		e, err := s.docs.ClaimEmail(ctx)
		if errors.Is(err, model.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.sendEmail(ctx, e); err != nil {
			if s.now().Sub(e.CreatedAt) < emailGiveUp {
				slog.WarnContext(ctx, "email not sent, will retry", "id", e.ID, "customer_id", e.CustomerID, "err", err)
				continue
			}
			slog.ErrorContext(ctx, "email given up", "id", e.ID, "customer_id", e.CustomerID, "subject", e.Subject, "err", err)
		}
		if err := s.docs.DeleteEmail(ctx, e.ID); err != nil {
			return err
		}
	}
}

// sendEmail sends e to the customer's current address. A customer without one is only logged.
func (s *BookingService) sendEmail(ctx context.Context, e model.Email) error {
	c, err := s.people.Get(ctx, e.CustomerID)
	if err != nil {
		return err
	}
	if c.Email == nil {
		slog.WarnContext(ctx, "customer has no email address", "customer_id", e.CustomerID, "subject", e.Subject)
		return nil
	}
	return s.mailer.Send(ctx, *c.Email, e.Subject, e.Body)
}

// Cancel cancels one of the customer's live bookings and declines its estimate, freeing the slot.
// It works while the estimate is draft, open or accepted, but not once it became an invoice or staff
// started the work. The status is set directly: the public /decline transition keeps `accepted` terminal.
func (s *BookingService) Cancel(ctx context.Context, customerID, id int64) (model.Booking, error) {
	var stream string
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		b, err := tx.GetBooking(ctx, customerID, id)
		if err != nil {
			return err
		}
		if b.CancelledAt != nil {
			return fmt.Errorf("%w: booking %d is already cancelled", model.ErrConflict, id)
		}
		if b.Work != model.WorkScheduled {
			return fmt.Errorf("%w: work on booking %d has already started", model.ErrConflict, id)
		}
		// A visit that took place must stay billable: cancelling would decline its estimate for good.
		if !b.VisitStart().After(s.now()) {
			return fmt.Errorf("%w: booking %d has already started", model.ErrConflict, id)
		}
		// Lock the estimate first: Convert holds the same lock, so it cannot slip in after the check below.
		est, err := tx.GetForUpdate(ctx, customerID, model.ParentEstimate, b.Estimate.ID)
		if err != nil {
			return err
		}
		if !model.EstimateLive(est.Status) {
			return fmt.Errorf("%w: estimate %d is %s and cannot be cancelled", model.ErrConflict, est.Number, est.Status)
		}
		converted, err := tx.HasConvertedInvoice(ctx, est.ID)
		if err != nil {
			return err
		}
		if converted {
			return fmt.Errorf("%w: estimate %d already became an invoice", model.ErrConflict, est.Number)
		}
		// Cancel the booking before declining: if staff started the work since the check above, nothing is
		// cancelled and the whole transaction rolls back, so the estimate is never declined for a visit in progress.
		// The repository locks the booking first, so a Start running now either wins (nothing is cancelled
		// here) or waits for this transaction.
		cancelled, err := tx.CancelBookingForEstimate(ctx, est.ID)
		if err != nil {
			return err
		}
		if !cancelled {
			return fmt.Errorf("%w: work on booking %d has already started", model.ErrConflict, id)
		}
		if err := tx.UpdateStatus(ctx, est.ID, model.StatusDeclined); err != nil {
			return err
		}
		stream, err = saveSync(ctx, s.sync, tx, model.SyncEstimateCancelled, est.ID)
		return err
	})
	if err != nil {
		return model.Booking{}, fmt.Errorf("cancel booking: %w", err)
	}
	mirror(ctx, s.sync, s.docs, stream)
	return s.Get(ctx, customerID, id)
}

// ListWork returns one page of the customer's work orders and the id to continue after, 0 on the
// last page.
func (s *BookingService) ListWork(ctx context.Context, f model.WorkFilter) (items []model.Booking, nextAfterID int64, err error) {
	if f.Limit < 1 {
		return nil, 0, fmt.Errorf("%w: limit must be at least 1", model.ErrValidation)
	}
	if f.Status != "" && !model.ValidWorkStatus(f.Status) {
		return nil, 0, fmt.Errorf("%w: unknown work order status %q", model.ErrValidation, f.Status)
	}
	limit := f.Limit
	f.Limit++
	items, err = s.docs.ListWorkOrders(ctx, f)
	if err != nil {
		return nil, 0, fmt.Errorf("list work orders: %w", err)
	}
	if len(items) > limit {
		items = items[:limit]
		nextAfterID = items[limit-1].WorkOrderID
	}
	return items, nextAfterID, nil
}

// Start marks a scheduled booking's work order in progress.
func (s *BookingService) Start(ctx context.Context, id int64) error {
	if err := s.docs.AdvanceWork(ctx, id, model.WorkScheduled, model.WorkInProgress, nil); err != nil {
		return fmt.Errorf("start work: %w", err)
	}
	return nil
}

// Complete marks an in-progress work order completed, saving the notes when given. The job of a
// recurring series is then billed: its estimate is accepted and turned into a draft invoice, unless
// the customer already converted it or declined it.
func (s *BookingService) Complete(ctx context.Context, id int64, notes *string) error {
	err := s.docs.WithTx(ctx, func(tx BillingDocumentRepository) error {
		// Lock the estimate before the booking (AdvanceWork locks it): Cancel and decline take them in that order,
		// so the other order could deadlock.
		customerID, estimateID, ok, err := tx.SeriesJobEstimate(ctx, id)
		if err != nil {
			return err
		}
		var est model.BillingDocument
		if ok {
			if est, err = tx.GetForUpdate(ctx, customerID, model.ParentEstimate, estimateID); err != nil {
				return err
			}
		}
		if err := tx.AdvanceWork(ctx, id, model.WorkInProgress, model.WorkCompleted, notes); err != nil {
			return err
		}
		if !ok || !model.EstimateLive(est.Status) {
			return nil
		}
		converted, err := tx.HasConvertedInvoice(ctx, est.ID)
		if err != nil || converted {
			return err
		}
		if est.Status != model.StatusAccepted {
			if err := tx.UpdateStatus(ctx, est.ID, model.StatusAccepted); err != nil {
				return err
			}
		}
		_, err = convertEstimate(ctx, tx, est, s.now())
		return err
	})
	if err != nil {
		return fmt.Errorf("complete work: %w", err)
	}
	return nil
}

// Get returns one of the customer's bookings.
func (s *BookingService) Get(ctx context.Context, customerID, id int64) (model.Booking, error) {
	b, err := s.docs.GetBooking(ctx, customerID, id)
	if err != nil {
		return model.Booking{}, fmt.Errorf("get booking: %w", err)
	}
	return b, nil
}

// List returns the customer's upcoming live bookings.
func (s *BookingService) List(ctx context.Context, customerID int64) ([]model.Booking, error) {
	bs, err := s.docs.ListUpcoming(ctx, customerID, s.now())
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	return bs, nil
}
