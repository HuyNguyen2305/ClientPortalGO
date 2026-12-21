package dto_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
)

func TestServiceRequestToModel(t *testing.T) {
	base := dto.ServiceRequest{Name: "Mow", DurationMinutes: 60, PriceCents: new(int64(5000))}

	t.Run("set_confirmed defaults to true", func(t *testing.T) {
		got, err := base.ToModel()
		require.NoError(t, err)
		assert.True(t, got.SetConfirmed)
		assert.Equal(t, int64(5000), got.PriceCents)
		assert.Empty(t, got.Items)
	})

	t.Run("explicit false is kept", func(t *testing.T) {
		req := base
		req.SetConfirmed = new(false)
		got, err := req.ToModel()
		require.NoError(t, err)
		assert.False(t, got.SetConfirmed)
	})

	t.Run("repeat rule and ends_on are mapped", func(t *testing.T) {
		req := base
		req.Repeat = dto.RepeatRequest{Unit: "weekly", Every: 2, Ends: "on_date", EndsOn: new("2026-12-31")}
		req.Items = []dto.ItemRequest{{Name: "Mow", Quantity: 1, UnitPriceCents: new(int64(5000))}}
		got, err := req.ToModel()
		require.NoError(t, err)
		assert.Equal(t, "weekly", got.Recurrence.Unit)
		assert.Equal(t, 2, got.Recurrence.Every)
		require.NotNil(t, got.Recurrence.EndsOn)
		assert.Equal(t, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), *got.Recurrence.EndsOn)
		require.Len(t, got.Items, 1)
	})

	t.Run("bad ends_on is a validation error", func(t *testing.T) {
		req := base
		req.Repeat.EndsOn = new("31/12/2026")
		_, err := req.ToModel()
		assert.ErrorIs(t, err, model.ErrValidation)
	})
}
