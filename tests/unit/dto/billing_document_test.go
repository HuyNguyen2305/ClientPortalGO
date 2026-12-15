package dto_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
)

func TestDocumentRequestToInput(t *testing.T) {
	req := dto.DocumentRequest{
		LocationID:   3,
		Title:        "Spring cleanup",
		DocumentDate: "2026-04-01",
		Items: []dto.ItemRequest{
			{Name: "Mow", Quantity: 2, UnitPriceCents: new(int64(1500))},
			{Name: "Edge", Description: new("front"), Quantity: 1, UnitPriceCents: new(int64(0))},
		},
	}

	got, err := req.ToInput()
	require.NoError(t, err)
	assert.Equal(t, int64(3), got.LocationID)
	assert.Equal(t, "Spring cleanup", got.Title)
	assert.Equal(t, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), got.DocumentDate)
	require.Len(t, got.Items, 2)
	assert.Equal(t, model.Item{Name: "Mow", Quantity: 2, UnitPriceCents: 1500}, got.Items[0])
	assert.Equal(t, "front", *got.Items[1].Description)

	for _, bad := range []string{"", "04/01/2026", "2026-13-01"} {
		req.DocumentDate = bad
		_, err := req.ToInput()
		assert.ErrorIs(t, err, model.ErrValidation, bad)
	}
}

func TestFromDocument(t *testing.T) {
	items := []model.Item{{ID: 1, Name: "Mow", Quantity: 2, UnitPriceCents: 1500}}
	base := model.BillingDocument{
		ID: 9, Number: 12, Status: model.StatusOpen, Title: "T", TotalCents: 3000, AmountPaidCents: 1000,
		DocumentDate: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), Location: model.Location{ID: 4}, Items: items,
	}

	t.Run("invoice with items shows payment fields", func(t *testing.T) {
		d := base
		d.ParentType = model.ParentInvoice
		got := dto.FromDocument(d, true)
		assert.Equal(t, "2026-04-01", got.DocumentDate)
		assert.Equal(t, "open", got.Status)
		assert.Equal(t, int64(4), got.Location.ID)
		assert.Equal(t, int64(3000), got.SubtotalCents)
		assert.Equal(t, int64(3000), got.TotalCents)
		require.Len(t, got.Items, 1)
		assert.Equal(t, int64(3000), got.Items[0].TotalCents)
		require.NotNil(t, got.AmountPaidCents)
		require.NotNil(t, got.BalanceDueCents)
		assert.Equal(t, int64(1000), *got.AmountPaidCents)
		assert.Equal(t, int64(2000), *got.BalanceDueCents)
	})

	t.Run("estimate omits payment fields", func(t *testing.T) {
		d := base
		d.ParentType = model.ParentEstimate
		got := dto.FromDocument(d, true)
		assert.Nil(t, got.AmountPaidCents)
		assert.Nil(t, got.BalanceDueCents)
	})

	t.Run("list item omits items", func(t *testing.T) {
		d := base
		d.ParentType = model.ParentInvoice
		assert.Empty(t, dto.ListItem(d).Items)
	})
}
