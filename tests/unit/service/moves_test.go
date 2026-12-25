package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/tests/unit/mocks"
)

func TestFollowMoves(t *testing.T) {
	today := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC) // fixedNow is 09:30 in Chicago
	nov14 := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T, moves []model.Move, err error) bookingFixture {
		f := newBookingFixture(t)
		sync := mocks.NewMockRecurringJobSync(t)
		sync.EXPECT().MovedVisits(mock.Anything, today).Return(moves, err)
		f.svc.WithRecurringJob(sync)
		return f
	}
	at := func(f bookingFixture, m time.Month, d, h int) time.Time {
		return time.Date(2026, m, d, h, 0, 0, 0, f.loc)
	}
	loc, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	oct30 := time.Date(2026, 10, 30, 9, 0, 0, 0, loc) // before the clock change

	t.Run("without RecurringJob nothing happens", func(t *testing.T) {
		require.NoError(t, newBookingFixture(t).svc.FollowMoves(context.Background()))
	})

	t.Run("the new day is saved at the booked time of day, with an email", func(t *testing.T) {
		f := setup(t, []model.Move{{BookingID: 8, BookedAt: oct30, KnownAt: oct30, Day: nov14}}, nil)
		f.docs.EXPECT().MoveBooking(mock.Anything, int64(8), mock.MatchedBy(at(f, 11, 14, 9).Equal)).Return(custID, "Weekly Service", nil).Once()
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, "Your visit has been moved", mock.MatchedBy(func(body string) bool {
			return strings.Contains(body, "Weekly Service") && strings.Contains(body, "Fri 30 Oct 2026") && strings.Contains(body, "Sat 14 Nov 2026 at 09:00")
		})).Return(nil).Once()
		require.NoError(t, f.svc.FollowMoves(context.Background()))
	})

	t.Run("a visit whose new time has just passed is saved without an email", func(t *testing.T) {
		f := setup(t, []model.Move{{BookingID: 8, BookedAt: oct30, KnownAt: oct30, Day: today}}, nil) // 09:00, now 09:30
		f.docs.EXPECT().MoveBooking(mock.Anything, int64(8), mock.Anything).Return(custID, "Weekly Service", nil).Once()
		require.NoError(t, f.svc.FollowMoves(context.Background()))
	})

	t.Run("one cancelled meanwhile is skipped, and one that fails does not stop the next", func(t *testing.T) {
		move := func(id int64) model.Move {
			return model.Move{BookingID: id, BookedAt: oct30, KnownAt: oct30, Day: nov14}
		}
		f := setup(t, []model.Move{move(1), move(2), move(3)}, nil)
		f.docs.EXPECT().MoveBooking(mock.Anything, int64(1), mock.Anything).Return(0, "", model.ErrNotFound).Once()
		f.docs.EXPECT().MoveBooking(mock.Anything, int64(2), mock.Anything).Return(0, "", assert.AnError).Once()
		f.docs.EXPECT().MoveBooking(mock.Anything, int64(3), mock.Anything).Return(custID, "Weekly Service", nil).Once()
		f.docs.EXPECT().SaveEmail(mock.Anything, custID, mock.Anything, mock.Anything).Return(nil).Once()
		assert.ErrorIs(t, f.svc.FollowMoves(context.Background()), assert.AnError)
	})

	t.Run("RecurringJob down", func(t *testing.T) {
		f := setup(t, nil, assert.AnError)
		assert.ErrorIs(t, f.svc.FollowMoves(context.Background()), assert.AnError)
	})
}
