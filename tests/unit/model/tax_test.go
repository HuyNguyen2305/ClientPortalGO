package model_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
)

func TestTaxRate(t *testing.T) {
	for _, tt := range []struct {
		rate          string
		subtotal, tax int64
	}{
		{"8.25", 10000, 825},
		{"8.25", 6500, 536},    // 536.25
		{"8.25", 9000, 743},    // 742.5 rounds up
		{"9.1875", 10000, 919}, // 918.75
		{"0", 10000, 0},
		{"8.25", 0, 0},
		{"10", 1_000_000_000_000_000_005, 100_000_000_000_000_001}, // no overflow
	} {
		r, err := model.ParseTaxRate(tt.rate)
		require.NoError(t, err)
		assert.Equal(t, tt.tax, r.On(tt.subtotal), "%s%% of %d", tt.rate, tt.subtotal)
	}
	for _, bad := range []string{"", "-1", "100", "8,25", "8.25%", "8.12345", "abc", "1e1", " 8", "."} {
		_, err := model.ParseTaxRate(bad)
		assert.Error(t, err, bad)
	}
}
