package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/tests/unit/mocks"
)

func TestBookMirrorsTheBooking(t *testing.T) {
	book := func(t *testing.T, syncErr error) (*mocks.MockRecurringJobSync, error) {
		f := newBookingFixture(t)
		rj := mocks.NewMockRecurringJobSync(t)
		f.svc.WithRecurringJob(rj)
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
		f.expectCount(0)
		f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(41), nil)
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.Anything).Return(int64(8), nil)
		f.docs.EXPECT().GetBooking(mock.Anything, custID, int64(8)).Return(model.Booking{ID: 8, CustomerID: custID, Service: biMonthly, Location: model.Location{ID: 7, Street: "1 Main St"}}, nil)
		rj.EXPECT().BookingCreated(mock.Anything, mock.MatchedBy(func(b model.Booking) bool {
			return b.ID == 8 && b.Service.Name == "Bi-Monthly Service" && b.Location.ID == 7
		})).Return(syncErr).Once()
		got, err := f.svc.Book(context.Background(), custID, validBooking())
		assert.Equal(t, "1 Main St", got.Location.Street, "the caller still gets the full address")
		return rj, err
	}

	t.Run("after the booking commits", func(t *testing.T) {
		_, err := book(t, nil)
		require.NoError(t, err)
	})
	t.Run("a sync failure does not fail the booking", func(t *testing.T) {
		_, err := book(t, errors.New("recurringjob is down"))
		require.NoError(t, err)
	})
}

// The portal row is committed before the sync runs, so a client that hangs up must not cancel the sync.
func TestMirrorOutlivesTheRequest(t *testing.T) {
	f := newBookingFixture(t)
	rj := mocks.NewMockRecurringJobSync(t)
	f.svc.WithRecurringJob(rj)
	f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
	f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
	f.expectCount(0)
	f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(41), nil)
	f.docs.EXPECT().CreateBooking(mock.Anything, mock.Anything).Return(int64(8), nil)
	f.docs.EXPECT().GetBooking(mock.Anything, custID, int64(8)).Return(model.Booking{ID: 8, CustomerID: custID, Service: biMonthly, Location: model.Location{ID: 7}}, nil)
	var syncCtxErr error
	rj.EXPECT().BookingCreated(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ model.Booking) error {
		syncCtxErr = ctx.Err()
		return nil
	}).Once()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.svc.Book(ctx, custID, validBooking())
	require.NoError(t, err)
	assert.NoError(t, syncCtxErr, "the sync must not see the cancelled request context")
}

func TestBookSeriesAndEndSeriesMirror(t *testing.T) {
	f := newBookingFixture(t)
	rj := mocks.NewMockRecurringJobSync(t)
	f.svc.WithRecurringJob(rj)
	f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
	f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
	f.docs.EXPECT().LockCustomer(mock.Anything, custID).Return(nil)
	f.docs.EXPECT().HasLiveSeries(mock.Anything, custID, int64(3)).Return(false, nil)
	f.docs.EXPECT().CountLiveSeries(mock.Anything, custID).Return(0, nil)
	f.docs.EXPECT().CreateSeries(mock.Anything, custID, int64(7), int64(3), mock.Anything, mock.Anything).Return(int64(5), nil)
	first := time.Date(2026, 11, 12, 7, 0, 0, 0, f.loc)
	rj.EXPECT().CheckSeries(weekly, mock.MatchedBy(first.Equal)).Return(nil).Once()
	rj.EXPECT().SeriesCreated(mock.Anything, int64(5), custID, int64(7), weekly, mock.MatchedBy(first.Equal)).Return(nil).Once()
	_, err := f.svc.BookSeries(context.Background(), custID, seriesInput())
	require.NoError(t, err)

	f.docs.EXPECT().EndSeries(mock.Anything, custID, int64(5)).Return(nil)
	rj.EXPECT().SeriesEnded(mock.Anything, int64(5), mock.Anything).Return(nil).Once()
	require.NoError(t, f.svc.EndSeries(context.Background(), custID, 5))
}

// A series RecurringJob cannot repeat exactly is refused up front, not booked and then silently left out.
func TestBookSeriesRefusesWhatRecurringJobCannotMirror(t *testing.T) {
	f := newBookingFixture(t)
	rj := mocks.NewMockRecurringJobSync(t)
	f.svc.WithRecurringJob(rj)
	f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
	f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
	rj.EXPECT().CheckSeries(weekly, mock.Anything).Return(errors.New("a monthly series on day 31 would differ")).Once()
	// No LockCustomer or CreateSeries expectation: reaching the transaction fails the test.
	_, err := f.svc.BookSeries(context.Background(), custID, seriesInput())
	require.ErrorIs(t, err, model.ErrValidation)
	assert.ErrorContains(t, err, "day 31")
}

func TestCancelBookingMirrorsTheEstimate(t *testing.T) {
	f := newBookingFixture(t)
	rj := mocks.NewMockRecurringJobSync(t)
	f.svc.WithRecurringJob(rj)
	live := model.Booking{ID: 8, CustomerID: custID, Estimate: model.BillingDocument{ID: 41}, StartsAt: fixedNow().Add(24 * time.Hour), Work: model.WorkScheduled}
	f.docs.EXPECT().GetBooking(mock.Anything, custID, int64(8)).Return(live, nil)
	f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentEstimate, int64(41)).
		Return(model.BillingDocument{ID: 41, Status: model.StatusOpen}, nil)
	f.docs.EXPECT().HasConvertedInvoice(mock.Anything, int64(41)).Return(false, nil)
	f.docs.EXPECT().CancelBookingForEstimate(mock.Anything, int64(41)).Return(true, nil)
	f.docs.EXPECT().UpdateStatus(mock.Anything, int64(41), model.StatusDeclined).Return(nil)
	rj.EXPECT().EstimateCancelled(mock.Anything, int64(41)).Return(errors.New("recurringjob is down")).Once()

	_, err := f.svc.Cancel(context.Background(), custID, 8)
	require.NoError(t, err)
}

func TestTransitionMirrorsACancelledVisit(t *testing.T) {
	t.Run("declining an estimate", func(t *testing.T) {
		f := newDocFixture(t)
		rj := mocks.NewMockRecurringJobSync(t)
		f.svc.WithRecurringJob(rj)
		f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentEstimate, int64(41)).Return(model.BillingDocument{ID: 41, Status: model.StatusOpen}, nil)
		f.docs.EXPECT().UpdateStatus(mock.Anything, int64(41), model.StatusDeclined).Return(nil)
		f.docs.EXPECT().CancelBookingForEstimate(mock.Anything, int64(41)).Return(true, nil)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentEstimate, int64(41)).Return(model.BillingDocument{ID: 41}, nil)
		f.docs.EXPECT().ListItems(mock.Anything, int64(41)).Return(nil, nil)
		rj.EXPECT().EstimateCancelled(mock.Anything, int64(41)).Return(nil).Once()
		_, err := f.svc.Transition(context.Background(), custID, model.ParentEstimate, 41, model.StatusDeclined)
		require.NoError(t, err)
	})

	t.Run("voiding a converted invoice", func(t *testing.T) {
		f := newDocFixture(t)
		rj := mocks.NewMockRecurringJobSync(t)
		f.svc.WithRecurringJob(rj)
		estimateID := int64(4)
		f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).
			Return(model.BillingDocument{ID: 9, Status: model.StatusDraft, ConvertedFromID: &estimateID}, nil)
		f.docs.EXPECT().UpdateStatus(mock.Anything, int64(9), model.StatusVoid).Return(nil)
		f.docs.EXPECT().CancelBookingForEstimate(mock.Anything, estimateID).Return(true, nil)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9}, nil)
		f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(nil, nil)
		rj.EXPECT().EstimateCancelled(mock.Anything, estimateID).Return(nil).Once()
		_, err := f.svc.Transition(context.Background(), custID, model.ParentInvoice, 9, model.StatusVoid)
		require.NoError(t, err)
	})

	t.Run("nothing to cancel, nothing mirrored", func(t *testing.T) {
		f := newDocFixture(t)
		rj := mocks.NewMockRecurringJobSync(t) // no expectation: any call fails the test
		f.svc.WithRecurringJob(rj)
		f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentEstimate, int64(41)).Return(model.BillingDocument{ID: 41, Status: model.StatusOpen}, nil)
		f.docs.EXPECT().UpdateStatus(mock.Anything, int64(41), model.StatusDeclined).Return(nil)
		f.docs.EXPECT().CancelBookingForEstimate(mock.Anything, int64(41)).Return(false, nil)
		f.docs.EXPECT().WorkStarted(mock.Anything, int64(41)).Return(false, nil)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentEstimate, int64(41)).Return(model.BillingDocument{ID: 41}, nil)
		f.docs.EXPECT().ListItems(mock.Anything, int64(41)).Return(nil, nil)
		_, err := f.svc.Transition(context.Background(), custID, model.ParentEstimate, 41, model.StatusDeclined)
		require.NoError(t, err)
	})
}

func TestRecordPaymentMirrorsOnlyAPaidInvoice(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status model.Status
		mirror bool
	}{
		{"paid in full", model.StatusPaid, true},
		{"partly paid", model.StatusPartiallyPaid, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDocFixture(t)
			rj := mocks.NewMockRecurringJobSync(t)
			f.svc.WithRecurringJob(rj)
			f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).
				Return(model.BillingDocument{ID: 9, ParentType: model.ParentInvoice, Status: model.StatusOpen, TotalCents: 6500}, nil)
			f.docs.EXPECT().AddPayment(mock.Anything, int64(9), int64(6500), model.StatusPaid, "", model.PaymentSource{}).Return(nil)
			f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9, Status: tt.status}, nil)
			f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(nil, nil)
			if tt.mirror {
				rj.EXPECT().InvoicePaid(mock.Anything, int64(9)).Return(nil).Once()
			}
			_, err := f.svc.RecordPayment(context.Background(), custID, 9, 6500, "", model.PaymentSource{})
			require.NoError(t, err)
		})
	}
}

func TestNilSyncSkips(t *testing.T) {
	f := newBookingFixture(t)
	f.docs.EXPECT().EndSeries(mock.Anything, custID, int64(5)).Return(nil)
	assert.NoError(t, f.svc.EndSeries(context.Background(), custID, 5))
}
