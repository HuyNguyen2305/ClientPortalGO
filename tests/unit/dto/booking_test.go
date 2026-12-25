package dto_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
)

func TestFromBooking(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := time.Date(2026, 7, 1, 13, 30, 0, 0, time.UTC) // 09:30 in New York (EDT)
	b := model.Booking{ID: 5, StartsAt: start, EndsAt: start.Add(time.Hour), Service: model.Service{ID: 2, Name: "Mow"}}

	got := dto.FromBooking(b, loc)
	assert.Equal(t, "2026-07-01", got.Date)
	assert.Equal(t, "09:30", got.Time)
	assert.Equal(t, 10, got.EndsAt.Hour())
	assert.False(t, got.Cancelled)
	assert.Equal(t, "Mow", got.Service.Name)

	assert.Nil(t, got.MovedFrom)

	moved := time.Date(2026, 12, 3, 14, 30, 0, 0, time.UTC) // 09:30 in New York (EST)
	b.MovedStartsAt = &moved
	got = dto.FromBooking(b, loc)
	assert.Equal(t, []string{"2026-12-03", "09:30"}, []string{got.Date, got.Time})
	assert.Equal(t, 10, got.EndsAt.Hour())
	require.NotNil(t, got.MovedFrom)
	assert.Equal(t, "2026-07-01", *got.MovedFrom)

	now := time.Now()
	b.CancelledAt = &now
	got = dto.FromBooking(b, loc)
	assert.True(t, got.Cancelled)
	assert.Equal(t, string(model.WorkCancelled), got.WorkOrder.Status, "a cancelled booking reports a cancelled work order")
}

func TestFromDays(t *testing.T) {
	mon := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tue := mon.AddDate(0, 0, 1)

	got := dto.FromDays([]time.Time{mon, tue}, nil, &tue)
	require.Len(t, got.Days, 2)
	assert.Equal(t, dto.Day{Date: "2026-06-01", Weekday: "Monday"}, got.Days[0])
	assert.Equal(t, "Tuesday", got.Days[1].Weekday)
	assert.Nil(t, got.Previous)
	require.NotNil(t, got.Next)
	assert.Equal(t, "2026-06-02", *got.Next)

	assert.NotNil(t, dto.FromDays(nil, nil, nil).Days, "no days must encode as [], not null")
}

func TestBookingRequestToInput(t *testing.T) {
	got := dto.BookingRequest{ServiceID: 1, LocationID: 2, Date: "2026-07-01", Time: "09:30"}.ToInput()
	assert.Equal(t, model.BookingInput{ServiceID: 1, LocationID: 2, Date: "2026-07-01", Time: "09:30"}, got)
}
