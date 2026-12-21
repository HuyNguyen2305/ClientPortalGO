package recurringjob_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/internal/recurringjob"
)

func TestRuleJSON(t *testing.T) {
	first := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC) // a Friday
	end := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		in      model.Recurrence
		want    string
		wantErr bool
	}{
		{"daily never", model.Recurrence{Unit: model.RepeatDaily, Every: 2, EndsKind: model.EndsNever},
			`{"frequency":"daily","interval":2,"endsType":"never"}`, false},
		{"weekly keeps the first weekday", model.Recurrence{Unit: model.RepeatWeekly, Every: 1, EndsKind: model.EndsAfter, EndsAfter: 5},
			`{"frequency":"weekly","interval":1,"weeklyPeriod":"every","weeklyDaysOfWeek":[5],"endsType":"after","endsAfterCount":5}`, false},
		{"monthly by weekday", model.Recurrence{Unit: model.RepeatMonthly, Every: 1, By: model.ByWeekday, EndsKind: model.EndsOnDate, EndsOn: &end},
			`{"frequency":"monthly","interval":1,"monthlyRepeatBy":"day_of_week","endsType":"on_date","endsOnDate":"2027-03-01"}`, false},
		{"monthly defaults to day of month, zero every is one", model.Recurrence{Unit: model.RepeatMonthly},
			`{"frequency":"monthly","interval":1,"monthlyRepeatBy":"day_of_month","endsType":"never"}`, false},
		{"yearly", model.Recurrence{Unit: model.RepeatYearly, Every: 1, EndsKind: model.EndsNever},
			`{"frequency":"yearly","interval":1,"yearlyRepeatBy":"day_of_year","endsType":"never"}`, false},
		{"monthly by weekday may start late in the month", model.Recurrence{Unit: model.RepeatMonthly, By: model.ByWeekday}, `{"frequency":"monthly","interval":1,"monthlyRepeatBy":"day_of_week","endsType":"never"}`, false},
		{"off has no rule", model.Recurrence{Unit: model.RepeatOff}, "", true},
		{"on date without a date", model.Recurrence{Unit: model.RepeatDaily, EndsKind: model.EndsOnDate}, "", true},
		{"unknown end", model.Recurrence{Unit: model.RepeatDaily, EndsKind: "sometime"}, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := recurringjob.RuleJSON(tc.in, first)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

// RecurringJob clamps a missing day to the month's last day; the portal skips it. Such series are not mirrored.
func TestRuleJSONRefusesDaysRecurringJobWouldClamp(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2028, m, d, 9, 0, 0, 0, time.UTC) }
	tests := []struct {
		name    string
		in      model.Recurrence
		first   time.Time
		wantErr bool
	}{
		{"monthly on the 28th", model.Recurrence{Unit: model.RepeatMonthly}, day(time.January, 28), false},
		{"monthly on the 29th", model.Recurrence{Unit: model.RepeatMonthly}, day(time.January, 29), true},
		{"monthly on the 5th Saturday by weekday", model.Recurrence{Unit: model.RepeatMonthly, By: model.ByWeekday}, day(time.January, 29), false},
		{"monthly on the 31st", model.Recurrence{Unit: model.RepeatMonthly, By: model.ByMonthday}, day(time.January, 31), true},
		{"yearly on 28 February", model.Recurrence{Unit: model.RepeatYearly}, day(time.February, 28), false},
		{"yearly on 29 February", model.Recurrence{Unit: model.RepeatYearly}, day(time.February, 29), true},
		{"yearly on 29 January", model.Recurrence{Unit: model.RepeatYearly}, day(time.January, 29), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := recurringjob.RuleJSON(tc.in, tc.first)
			if tc.wantErr {
				assert.ErrorContains(t, err, "cannot start") // the customer sees this text in a 400
				assert.NotContains(t, err.Error(), "RecurringJob")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
