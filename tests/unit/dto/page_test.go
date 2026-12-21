package dto_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
)

func TestParseLimit(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{"empty defaults to 20", "", 20, false},
		{"lowest", "1", 1, false},
		{"highest", "100", 100, false},
		{"zero", "0", 0, true},
		{"over the max", "101", 0, true},
		{"negative", "-5", 0, true},
		{"not a number", "abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dto.ParseLimit(tt.raw)
			if tt.wantErr {
				assert.ErrorIs(t, err, model.ErrValidation)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMapSlice(t *testing.T) {
	double := func(n int) int { return n * 2 }

	assert.Equal(t, []int{2, 4}, dto.MapSlice([]int{1, 2}, double))

	out := dto.MapSlice(nil, double)
	require.NotNil(t, out)
	b, err := json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, `[]`, string(b), "an empty list must encode as [], not null")
}
