package service_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/tests/unit/mocks"
)

// dueSeries is a weekly series whose first job is tomorrow, 07:00, with no job placed yet.
func dueSeries(f bookingFixture) model.SeriesRun {
	return model.SeriesRun{ID: 5, ServiceID: 3, CustomerID: custID, LocationID: 7,
		FirstStart:       time.Date(2026, 11, 12, 7, 0, 0, 0, f.loc),
		GeneratedThrough: time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)}
}

var nov12 = time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)

func TestGenerateDue(t *testing.T) {
	t.Run("places the job that falls due and moves the cursor", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		f.docs.EXPECT().Create(mock.Anything, mock.MatchedBy(func(d model.BillingDocument) bool {
			return d.ParentType == model.ParentEstimate && d.CustomerID == custID && d.Status == model.StatusOpen &&
				d.TotalCents == 4500 && len(d.Items) == 2
		})).Return(int64(41), nil)
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.MatchedBy(func(b model.Booking) bool {
			return b.SeriesID != nil && *b.SeriesID == 5 && b.Estimate.ID == 41 && b.Location.ID == 7 &&
				b.StartsAt.Equal(time.Date(2026, 11, 12, 7, 0, 0, 0, f.loc)) && b.EndsAt.Sub(b.StartsAt) == 30*time.Minute
		})).Return(int64(8), nil)
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a taken slot is skipped, saved for RecurringJob and the customer, and the cursor still moves", func(t *testing.T) {
		f := newBookingFixture(t)
		sync := mocks.NewMockRecurringJobSync(t) // the skip is saved for RetrySyncs, not sent from here
		sync.EXPECT().MovedDay(mock.Anything, int64(5), nov12).Return(time.Time{}, false, nil).Once()
		f.svc.WithRecurringJob(sync)
		f.docs.EXPECT().SaveSkippedVisit(mock.Anything, int64(5), nov12).Return(nil).Once()
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
		busy := model.Interval{Start: time.Date(2026, 11, 12, 7, 15, 0, 0, f.loc), End: time.Date(2026, 11, 12, 7, 45, 0, 0, f.loc)}
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return([]model.Interval{busy}, nil)
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, mock.Anything, mock.MatchedBy(func(body string) bool {
			return strings.Contains(body, "Thu 12 Nov 2026") && strings.Contains(body, "Weekly Service")
		})).Return(nil).Once()
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a taken slot whose visit staff moved is booked on the new day", func(t *testing.T) {
		f := newBookingFixture(t)
		sync := mocks.NewMockRecurringJobSync(t)
		sync.EXPECT().MovedDay(mock.Anything, int64(5), nov12).Return(nov12.AddDate(0, 0, 2), true, nil).Once()
		f.svc.WithRecurringJob(sync) // no SaveSkippedVisit expectation: a call fails the test
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
		busy := model.Interval{Start: time.Date(2026, 11, 12, 7, 15, 0, 0, f.loc), End: time.Date(2026, 11, 12, 7, 45, 0, 0, f.loc)}
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return([]model.Interval{busy}, nil)
		f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(41), nil).Once()
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.MatchedBy(func(b model.Booking) bool {
			return b.StartsAt.Equal(time.Date(2026, 11, 12, 7, 0, 0, 0, f.loc)) &&
				b.MovedStartsAt != nil && b.MovedStartsAt.Equal(time.Date(2026, 11, 14, 7, 0, 0, 0, f.loc))
		})).Return(int64(8), nil).Once()
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, "Your visit has been moved", mock.Anything).Return(nil).Once()
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a visit is not skipped when its email cannot be saved", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
		busy := model.Interval{Start: time.Date(2026, 11, 12, 7, 15, 0, 0, f.loc), End: time.Date(2026, 11, 12, 7, 45, 0, 0, f.loc)}
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return([]model.Interval{busy}, nil)
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, mock.Anything, mock.Anything).Return(assert.AnError)
		assert.ErrorIs(t, f.svc.GenerateDue(context.Background()), assert.AnError) // no AdvanceSeries: the next run tries again
	})

	t.Run("a job whose time has passed is skipped, and RecurringJob keeps it", func(t *testing.T) {
		f := newBookingFixture(t)
		f.svc.WithRecurringJob(mocks.NewMockRecurringJobSync(t)) // no SaveSkippedVisit expectation: a call fails the test
		run := dueSeries(f)
		run.FirstStart = time.Date(2026, 11, 11, 9, 0, 0, 0, f.loc) // today 09:00, before the 09:30 clock
		run.GeneratedThrough = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		daily := weekly
		daily.Recurrence.Unit = model.RepeatDaily
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(run, nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(daily, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(41), nil).Once() // Nov 12 only
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.Anything).Return(int64(8), nil).Once()
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a series another instance holds is left alone", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(model.SeriesRun{}, model.ErrNotFound)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("nothing due", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return(nil, nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("the last job of a finite series ends it", func(t *testing.T) {
		f := newBookingFixture(t)
		one := weekly
		one.Recurrence.EndsKind, one.Recurrence.EndsAfter = model.EndsAfter, 1
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(one, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(41), nil)
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.Anything).Return(int64(8), nil)
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, true).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	// The repository hides deleted services, so a deleted template is a service that is not found.
	for _, synced := range []bool{false, true} {
		t.Run(fmt.Sprintf("a deleted template places nothing and ends the series, sync %t", synced), func(t *testing.T) {
			f := newBookingFixture(t)
			if synced {
				f.svc.WithRecurringJob(mocks.NewMockRecurringJobSync(t)) // saved for RetrySyncs, not sent from here
				f.docs.EXPECT().SaveSync(mock.Anything, model.SyncSeriesEnded, int64(5)).Return("series:5", nil).Once()
			}
			f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
			f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
			f.services.EXPECT().Get(mock.Anything, int64(3)).Return(model.Service{}, fmt.Errorf("get service 3: %w", model.ErrNotFound))
			f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, true).Return(nil)
			require.NoError(t, f.svc.GenerateDue(context.Background()))
		})
	}

	t.Run("a service that cannot be read does not end the series", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(model.Service{}, assert.AnError)
		assert.ErrorIs(t, f.svc.GenerateDue(context.Background()), assert.AnError)
	})

	t.Run("one failing series does not stop the next", func(t *testing.T) {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5, 6}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(model.SeriesRun{}, assert.AnError)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(6)).Return(model.SeriesRun{}, model.ErrNotFound)
		assert.ErrorIs(t, f.svc.GenerateDue(context.Background()), assert.AnError)
	})
}

func TestGenerateDueSendsSavedEmails(t *testing.T) {
	saved := func(id, customerID int64, age time.Duration) model.Email {
		return model.Email{ID: id, CustomerID: customerID, Subject: "Subject", Body: "Body", CreatedAt: fixedNow().Add(-age)}
	}
	ann := model.Customer{ID: custID, Email: ptr("ann@example.com")}
	setup := func(t *testing.T, due ...model.Email) bookingFixture {
		f := newBookingFixture(t)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return(nil, nil)
		*f.due = due
		return f
	}

	t.Run("a sent email is removed", func(t *testing.T) {
		f := setup(t, saved(1, custID, 0))
		f.people.EXPECT().Get(mock.Anything, custID).Return(ann, nil)
		f.mailer.EXPECT().Send(mock.Anything, "ann@example.com", "Subject", "Body").Return(nil).Once()
		f.docs.EXPECT().DeleteEmail(mock.Anything, int64(1)).Return(nil).Once()
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a failed one is kept, does not fail the run and does not hold up the next", func(t *testing.T) {
		f := setup(t, saved(1, custID, 71*time.Hour), saved(2, custID+1, 0))
		f.people.EXPECT().Get(mock.Anything, custID).Return(ann, nil)
		f.people.EXPECT().Get(mock.Anything, custID+1).Return(model.Customer{ID: custID + 1, Email: ptr("bob@example.com")}, nil)
		f.mailer.EXPECT().Send(mock.Anything, "ann@example.com", mock.Anything, mock.Anything).Return(assert.AnError).Once()
		f.mailer.EXPECT().Send(mock.Anything, "bob@example.com", mock.Anything, mock.Anything).Return(nil).Once()
		f.docs.EXPECT().DeleteEmail(mock.Anything, int64(2)).Return(nil).Once() // not 1
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("one still failing after 3 days is dropped", func(t *testing.T) {
		f := setup(t, saved(1, custID, 73*time.Hour))
		f.people.EXPECT().Get(mock.Anything, custID).Return(ann, nil)
		f.mailer.EXPECT().Send(mock.Anything, "ann@example.com", mock.Anything, mock.Anything).Return(assert.AnError).Once()
		f.docs.EXPECT().DeleteEmail(mock.Anything, int64(1)).Return(nil).Once()
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a customer without an email is dropped, not mailed", func(t *testing.T) {
		f := setup(t, saved(1, custID, 0))
		f.people.EXPECT().Get(mock.Anything, custID).Return(model.Customer{ID: custID}, nil)
		f.docs.EXPECT().DeleteEmail(mock.Anything, int64(1)).Return(nil).Once()
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a customer that cannot be read is tried again", func(t *testing.T) {
		f := setup(t, saved(1, custID, 0))
		f.people.EXPECT().Get(mock.Anything, custID).Return(model.Customer{}, assert.AnError)
		require.NoError(t, f.svc.GenerateDue(context.Background())) // no DeleteEmail
	})
}

func TestEndSeries(t *testing.T) {
	f := newBookingFixture(t)
	f.docs.EXPECT().EndSeries(mock.Anything, custID, int64(5)).Return(nil).Once()
	assert.NoError(t, f.svc.EndSeries(context.Background(), custID, 5))
	f.docs.EXPECT().EndSeries(mock.Anything, custID, int64(6)).Return(model.ErrNotFound).Once()
	assert.ErrorIs(t, f.svc.EndSeries(context.Background(), custID, 6), model.ErrNotFound)
}

func TestCompleteSeriesJob(t *testing.T) {
	est := func(s model.Status) model.BillingDocument {
		return model.BillingDocument{ID: 41, CustomerID: custID, Status: s, Title: "Weekly Service", Location: model.Location{ID: 7}}
	}
	tests := []struct {
		name        string
		series      bool
		estimate    model.BillingDocument
		converted   bool
		wantAccept  bool // the estimate is set accepted first
		wantInvoice bool
	}{
		{"not a series job", false, model.BillingDocument{}, false, false, false},
		{"open estimate", true, est(model.StatusOpen), false, true, true},
		{"draft estimate", true, est(model.StatusDraft), false, true, true},
		{"accepted estimate", true, est(model.StatusAccepted), false, false, true},
		{"declined estimate", true, est(model.StatusDeclined), false, false, false},
		{"already converted", true, est(model.StatusAccepted), true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newBookingFixture(t)
			advance := f.docs.EXPECT().AdvanceWork(mock.Anything, int64(9), model.WorkInProgress, model.WorkCompleted, mock.Anything).Return(nil)
			f.docs.EXPECT().SeriesJobEstimate(mock.Anything, int64(9)).Return(custID, int64(41), tt.series, nil)
			if tt.series {
				// The estimate is locked before the booking: Cancel and decline lock in that order too.
				lock := f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentEstimate, int64(41)).Return(tt.estimate, nil)
				advance.NotBefore(lock.Call)
			}
			if tt.series && tt.estimate.Status != model.StatusDeclined {
				f.docs.EXPECT().HasConvertedInvoice(mock.Anything, int64(41)).Return(tt.converted, nil)
			}
			if tt.wantAccept {
				f.docs.EXPECT().UpdateStatus(mock.Anything, int64(41), model.StatusAccepted).Return(nil).Once()
			}
			if tt.wantInvoice && !tt.converted {
				f.docs.EXPECT().ListItems(mock.Anything, int64(41)).Return([]model.Item{{ID: 1, Name: "Visit", Quantity: 1, UnitPriceCents: 3000}}, nil)
				f.docs.EXPECT().Create(mock.Anything, mock.MatchedBy(func(d model.BillingDocument) bool {
					return d.ParentType == model.ParentInvoice && d.Status == model.StatusDraft && d.TotalCents == 3000 &&
						d.ConvertedFromID != nil && *d.ConvertedFromID == 41 && d.Items[0].ID == 0
				})).Return(int64(60), nil).Once()
			}
			assert.NoError(t, f.svc.Complete(context.Background(), 9, nil))
		})
	}
}

func ptr[T any](v T) *T { return &v }

// A service's new repeat rule reaches its running series in the job run.
func TestGenerateDueFollowsANewRule(t *testing.T) {
	daily := weekly
	daily.Recurrence.Unit = model.RepeatDaily
	// begun has placed its visit of Nov 12, so the next daily one is Nov 13.
	begun := func(f bookingFixture) model.SeriesRun {
		run := dueSeries(f)
		run.GeneratedThrough, run.RuleChanged = nov12, true
		return run
	}
	setup := func(t *testing.T, run func(bookingFixture) model.SeriesRun, svc model.Service) bookingFixture {
		f := newBookingFixture(t)
		f.svc.WithRecurringJob(mocks.NewMockRecurringJobSync(t)) // steps are saved for RetrySyncs, not sent from here
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(run(f), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(svc, nil)
		return f
	}
	nov13 := func(f bookingFixture) any {
		return mock.MatchedBy(time.Date(2026, 11, 13, 7, 0, 0, 0, f.loc).Equal)
	}

	t.Run("a series that has begun is split at its next visit", func(t *testing.T) {
		f := setup(t, begun, daily)
		f.docs.EXPECT().CountSeriesVisits(mock.Anything, int64(5)).Return(1, nil)
		f.docs.EXPECT().SplitSeries(mock.Anything, int64(5), nov13(f), 1).Return(int64(6), nil)
		f.docs.EXPECT().SaveSync(mock.Anything, model.SyncSeriesEnded, int64(6)).Return("series:6", nil)
		f.docs.EXPECT().SaveSync(mock.Anything, model.SyncSeriesCreated, int64(5)).Return("series:5", nil)
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("a running step postpones the split", func(t *testing.T) {
		f := setup(t, begun, daily)
		f.docs.EXPECT().CountSeriesVisits(mock.Anything, int64(5)).Return(1, nil)
		f.docs.EXPECT().SplitSeries(mock.Anything, int64(5), nov13(f), 1).Return(int64(0), model.ErrConflict)
		require.NoError(t, f.svc.GenerateDue(context.Background())) // no AdvanceSeries: nothing is placed meanwhile
	})

	t.Run("a series with nothing placed only updates its job", func(t *testing.T) {
		f := setup(t, func(f bookingFixture) model.SeriesRun {
			run := dueSeries(f)
			run.FirstStart, run.GeneratedThrough, run.RuleChanged = run.FirstStart.AddDate(0, 0, 30), nov12.AddDate(0, 0, 29), true
			return run
		}, daily)
		f.docs.EXPECT().KeepSeriesRule(mock.Anything, int64(5)).Return(nil)
		f.docs.EXPECT().SaveSync(mock.Anything, model.SyncSeriesRuleChanged, int64(5)).Return("series:5", nil)
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	onNov12 := nov12
	for name, end := range map[string]func(*model.Recurrence){
		"count used up": func(r *model.Recurrence) { r.EndsKind, r.EndsAfter = model.EndsAfter, 1 },
		"end date past": func(r *model.Recurrence) { r.EndsKind, r.EndsOn = model.EndsOnDate, &onNov12 },
	} {
		t.Run("a new rule without a next visit ends the series: "+name, func(t *testing.T) {
			svc := daily
			end(&svc.Recurrence)
			f := setup(t, begun, svc)
			f.docs.EXPECT().CountSeriesVisits(mock.Anything, int64(5)).Return(1, nil)
			f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, true).Return(nil)
			f.docs.EXPECT().SaveSync(mock.Anything, model.SyncSeriesEnded, int64(5)).Return("series:5", nil)
			require.NoError(t, f.svc.GenerateDue(context.Background()))
		})
	}
}
