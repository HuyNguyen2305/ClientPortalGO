package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/tests/unit/mocks"
)

type staffFixture struct {
	bookingFixture
	staff *mocks.MockStaffSchedule
}

func TestStaffVisitsHoldTheirTimes(t *testing.T) {
	nov12 := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T, from time.Time, err error) staffFixture {
		f := newBookingFixture(t)
		staff := mocks.NewMockStaffSchedule(t)
		busy := []model.Interval{{Start: time.Date(2026, 11, 12, 7, 15, 0, 0, f.loc), End: time.Date(2026, 11, 12, 8, 0, 0, 0, f.loc)}}
		if err != nil {
			busy = nil
		}
		staff.EXPECT().StaffVisits(mock.Anything, from, nov12).Return(busy, err).Once()
		f.svc.WithStaffSchedule(staff)
		return staffFixture{f, staff}
	}

	t.Run("they are not offered", func(t *testing.T) {
		f := setup(t, nov12, nil)
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		_, slots, err := f.svc.Slots(context.Background(), 2, "2026-11-12")
		require.NoError(t, err)
		assert.Equal(t, "08:00", slots[0])
	})

	t.Run("and cannot be booked", func(t *testing.T) {
		f := setup(t, nov12, nil) // no Create expectation: writing fails the test
		released := 0
		f.staff.EXPECT().HoldSchedule(mock.Anything).Return(func() { released++ }, nil).Once()
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
		_, err := f.svc.Book(context.Background(), custID, validBooking()) // 07:00 for 30 minutes
		assert.ErrorIs(t, err, model.ErrConflict)
		assert.Equal(t, 1, released)
	})

	// booked lets a booking be written and mirrored; log gets each step that matters. Without moves, asking for them fails.
	booked := func(f staffFixture, log *[]string, moves func(context.Context, time.Time) ([]model.Move, error)) {
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
		f.docs.EXPECT().LockCustomer(mock.Anything, custID).Return(nil)
		f.docs.EXPECT().CountUpcomingSingles(mock.Anything, custID, mock.Anything).Return(0, nil)
		f.docs.EXPECT().Create(mock.Anything, mock.Anything).Return(int64(31), nil)
		f.docs.EXPECT().CreateBooking(mock.Anything, mock.Anything).Return(int64(11), nil)
		f.docs.EXPECT().SaveSync(mock.Anything, model.SyncBookingCreated, int64(11)).Return("booking:11", nil)
		f.docs.EXPECT().ClaimSync(mock.Anything, "booking:11").Return(model.Sync{ID: 1, Step: model.SyncBookingCreated, LocalID: 11}, nil).Once()
		f.docs.EXPECT().ClaimSync(mock.Anything, "booking:11").Return(model.Sync{}, model.ErrNotFound).Once()
		f.docs.EXPECT().DeleteSync(mock.Anything, int64(1)).Return(nil)
		f.docs.EXPECT().GetBooking(mock.Anything, custID, int64(11)).Return(model.Booking{ID: 11}, nil)
		sync := mocks.NewMockRecurringJobSync(t)
		if moves != nil {
			sync.EXPECT().MovedVisits(mock.Anything, mock.Anything).RunAndReturn(moves).Once()
		}
		sync.EXPECT().BookingCreated(mock.Anything, int64(11)).RunAndReturn(func(context.Context, int64) error {
			*log = append(*log, "mirrored")
			return nil
		})
		f.svc.WithRecurringJob(sync)
	}

	t.Run("the schedule is held until the booking is mirrored", func(t *testing.T) {
		f := newBookingFixture(t)
		staff := mocks.NewMockStaffSchedule(t)
		var log []string
		staff.EXPECT().HoldSchedule(mock.Anything).RunAndReturn(func(context.Context) (func(), error) {
			log = append(log, "held")
			return func() { log = append(log, "released") }, nil
		}).Once()
		staff.EXPECT().StaffVisits(mock.Anything, nov12, nov12).RunAndReturn(func(context.Context, time.Time, time.Time) ([]model.Interval, error) {
			log = append(log, "asked")
			return nil, nil
		}).Once()
		f.svc.WithStaffSchedule(staff)
		booked(staffFixture{f, staff}, &log, func(context.Context, time.Time) ([]model.Move, error) {
			log = append(log, "moves")
			return nil, assert.AnError // unknown moves do not stop the booking either
		})
		_, err := f.svc.Book(context.Background(), custID, validBooking())
		require.NoError(t, err)
		assert.Equal(t, []string{"held", "moves", "asked", "mirrored", "released"}, log)
	})

	t.Run("a schedule that cannot be held does not stop the booking", func(t *testing.T) {
		f := setup(t, nov12, assert.AnError)
		f.staff.EXPECT().HoldSchedule(mock.Anything).Return(nil, assert.AnError).Once()
		booked(f, new([]string), nil)
		_, err := f.svc.Book(context.Background(), custID, validBooking())
		require.NoError(t, err)
	})

	t.Run("a recurring visit there is skipped", func(t *testing.T) {
		f := setup(t, nov12.AddDate(0, 0, -1), nil)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f.bookingFixture), nil)
		f.services.EXPECT().Get(mock.Anything, int64(3)).Return(weekly, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, mock.Anything, mock.Anything).Return(nil).Once()
		f.docs.EXPECT().AdvanceSeries(mock.Anything, int64(5), nov12, false).Return(nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})

	t.Run("when RecurringJob is down the portal goes by its own bookings", func(t *testing.T) {
		f := setup(t, nov12, assert.AnError)
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.docs.EXPECT().BusyIntervals(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		_, slots, err := f.svc.Slots(context.Background(), 2, "2026-11-12")
		require.NoError(t, err)
		assert.Equal(t, "07:00", slots[0])
	})

	t.Run("nothing due asks nothing", func(t *testing.T) {
		f := newBookingFixture(t)
		f.svc.WithStaffSchedule(mocks.NewMockStaffSchedule(t))
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return(nil, nil)
		require.NoError(t, f.svc.GenerateDue(context.Background()))
	})
}
