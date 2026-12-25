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

func TestStaffVisitsHoldTheirTimes(t *testing.T) {
	nov12 := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T, from time.Time, err error) bookingFixture {
		f := newBookingFixture(t)
		staff := mocks.NewMockStaffSchedule(t)
		busy := []model.Interval{{Start: time.Date(2026, 11, 12, 7, 15, 0, 0, f.loc), End: time.Date(2026, 11, 12, 8, 0, 0, 0, f.loc)}}
		if err != nil {
			busy = nil
		}
		staff.EXPECT().StaffVisits(mock.Anything, from, nov12).Return(busy, err).Once()
		f.svc.WithStaffSchedule(staff)
		return f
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
		f.services.EXPECT().Get(mock.Anything, int64(2)).Return(biMonthly, nil)
		f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
		_, err := f.svc.Book(context.Background(), custID, validBooking()) // 07:00 for 30 minutes
		assert.ErrorIs(t, err, model.ErrConflict)
	})

	t.Run("a recurring visit there is skipped", func(t *testing.T) {
		f := setup(t, nov12.AddDate(0, 0, -1), nil)
		f.docs.EXPECT().ListDueSeries(mock.Anything, nov12).Return([]int64{5}, nil)
		f.docs.EXPECT().LockSeries(mock.Anything, int64(5)).Return(dueSeries(f), nil)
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
