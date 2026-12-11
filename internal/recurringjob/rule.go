package recurringjob

import (
	"encoding/json"
	"fmt"
	"time"

	"clientportal/internal/model"
)

// rule is RecurringJob_Go's recurrence JSON (internal/recurrence.Rule there); only the fields the portal can express.
type rule struct {
	Frequency        string `json:"frequency"`
	Interval         int    `json:"interval"`
	WeeklyPeriod     string `json:"weeklyPeriod,omitempty"`
	WeeklyDaysOfWeek []int  `json:"weeklyDaysOfWeek,omitempty"`
	MonthlyRepeatBy  string `json:"monthlyRepeatBy,omitempty"`
	YearlyRepeatBy   string `json:"yearlyRepeatBy,omitempty"`
	EndsType         string `json:"endsType"`
	EndsAfterCount   int    `json:"endsAfterCount,omitempty"`
	EndsOnDate       string `json:"endsOnDate,omitempty"`
}

// RuleJSON converts a portal recurrence into RecurringJob_Go's rule for a series whose first visit is on first
// (a business-local date). Weekly and yearly rules repeat on the first visit's weekday and date, as the portal's do.
// RecurringJob_Go clamps a monthly day-of-month (or Feb 29) rule to the month's last day, while the portal skips
// that month, so those series are refused rather than mirrored with visits the portal never books. An nth-weekday
// rule (even the 5th Friday) is fine: RecurringJob skips a month without that weekday, as the portal does.
func RuleJSON(r model.Recurrence, first time.Time) ([]byte, error) {
	out := rule{Interval: max(r.Every, 1), EndsType: r.EndsKind}
	switch r.Unit {
	case model.RepeatDaily:
		out.Frequency = "daily"
	case model.RepeatWeekly:
		out.Frequency, out.WeeklyPeriod, out.WeeklyDaysOfWeek = "weekly", "every", []int{int(first.Weekday())}
	case model.RepeatMonthly:
		out.Frequency, out.MonthlyRepeatBy = "monthly", "day_of_month"
		if r.By == model.ByWeekday {
			out.MonthlyRepeatBy = "day_of_week"
		} else if first.Day() > 28 {
			return nil, fmt.Errorf("a monthly series on day %d would differ in RecurringJob (it clamps short months)", first.Day())
		}
	case model.RepeatYearly:
		out.Frequency, out.YearlyRepeatBy = "yearly", "day_of_year"
		if first.Month() == time.February && first.Day() == 29 {
			return nil, fmt.Errorf("a yearly series on 29 February would differ in RecurringJob (it clamps to 28 February)")
		}
	default:
		return nil, fmt.Errorf("recurrence unit %q has no RecurringJob rule", r.Unit)
	}
	switch r.EndsKind {
	case model.EndsNever, "":
		out.EndsType = "never"
	case model.EndsAfter:
		out.EndsType, out.EndsAfterCount = "after", r.EndsAfter
	case model.EndsOnDate:
		if r.EndsOn == nil {
			return nil, fmt.Errorf("recurrence ends on a date but has none")
		}
		out.EndsType, out.EndsOnDate = "on_date", r.EndsOn.Format(time.DateOnly)
	default:
		return nil, fmt.Errorf("recurrence end %q has no RecurringJob rule", r.EndsKind)
	}
	return json.Marshal(out)
}
