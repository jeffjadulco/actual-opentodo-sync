package recur

import (
	"testing"

	"github.com/jeffjadulco/actual-opentodo-sync/internal/actual"
)

func recur(freq string, mutate ...func(*actual.RecurConfig)) actual.ScheduleDate {
	cfg := actual.RecurConfig{Frequency: freq, Interval: 1, Start: "2026-01-03"}
	for _, m := range mutate {
		m(&cfg)
	}
	return actual.ScheduleDate{Recurring: cfg}
}

func TestToRule(t *testing.T) {
	tests := []struct {
		name     string
		date     actual.ScheduleDate
		due      string
		want     string
		warnings bool
	}{
		{
			name: "one-off schedule has no rule",
			date: actual.ScheduleDate{OneTime: "2026-12-01"},
			due:  "2026-12-01",
			want: "",
		},
		{
			name: "daily",
			date: recur("daily"),
			due:  "2026-01-03",
			want: "every day",
		},
		{
			name: "every three days",
			date: recur("daily", func(c *actual.RecurConfig) { c.Interval = 3 }),
			due:  "2026-01-03",
			want: "every 3 days",
		},
		{
			name: "weekly on Saturday",
			date: recur("weekly"),
			due:  "2026-01-03",
			want: "every saturday",
		},
		{
			name: "every two weeks",
			date: recur("weekly", func(c *actual.RecurConfig) { c.Interval = 2 }),
			due:  "2026-01-03",
			want: "every 2 weeks",
		},
		{
			name: "monthly keeps the day of the due date",
			date: recur("monthly"),
			due:  "2026-01-15",
			want: "every month",
		},
		{
			name: "every two months",
			date: recur("monthly", func(c *actual.RecurConfig) { c.Interval = 2 }),
			due:  "2026-01-15",
			want: "every 2 months",
		},
		{
			name: "monthly on the 15th",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Patterns = []actual.Pattern{{Value: 15, Type: "day"}}
			}),
			due:  "2026-01-15",
			want: "every 15th",
		},
		{
			name: "monthly last day",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Patterns = []actual.Pattern{{Value: -1, Type: "day"}}
			}),
			due:  "2026-01-31",
			want: "every last day",
		},
		{
			name: "monthly on the second Tuesday",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Patterns = []actual.Pattern{{Value: 2, Type: "TU"}}
			}),
			due:  "2026-01-13",
			want: "every 2nd tuesday",
		},
		{
			name: "monthly on the last Friday",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Patterns = []actual.Pattern{{Value: -1, Type: "FR"}}
			}),
			due:  "2026-01-30",
			want: "every last friday",
		},
		{
			name: "yearly",
			date: recur("yearly"),
			due:  "2026-02-01",
			want: "every year",
		},
		{
			name: "every two years",
			date: recur("yearly", func(c *actual.RecurConfig) { c.Interval = 2 }),
			due:  "2026-02-01",
			want: "every 2 years",
		},
		{
			name: "until date",
			date: recur("daily", func(c *actual.RecurConfig) {
				c.EndMode = "on_date"
				c.EndDate = "2026-12-31"
			}),
			due:  "2026-01-03",
			want: "every day until 2026-12-31",
		},
		{
			name: "after N occurrences",
			date: recur("weekly", func(c *actual.RecurConfig) {
				c.EndMode = "after_n_occurrences"
				c.EndOccurrences = 10
			}),
			due:  "2026-01-03",
			want: "every saturday for 10 times",
		},
		{
			name: "two weekdays in one month has no exact rule",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Patterns = []actual.Pattern{{Value: 1, Type: "MO"}, {Value: 3, Type: "WE"}}
			}),
			due:      "2026-01-05",
			want:     "every month",
			warnings: true,
		},
		{
			name: "monthly interval with a day pattern is approximated",
			date: recur("monthly", func(c *actual.RecurConfig) {
				c.Interval = 3
				c.Patterns = []actual.Pattern{{Value: 15, Type: "day"}}
			}),
			due:      "2026-01-15",
			want:     "every 3 months",
			warnings: true,
		},
		{
			name: "weekend solving is reported",
			date: recur("daily", func(c *actual.RecurConfig) { c.SkipWeekend = true }),
			due:  "2026-01-03",
			want: "every day",
			// Still produces a rule, plus a warning.
			warnings: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, warnings := ToRule(tc.date, tc.due)
			if got != tc.want {
				t.Fatalf("ToRule() = %q, want %q", got, tc.want)
			}
			if tc.warnings && len(warnings) == 0 {
				t.Fatalf("expected a warning, got none")
			}
			if !tc.warnings && len(warnings) > 0 {
				t.Fatalf("unexpected warnings: %v", warnings)
			}
		})
	}
}

func TestOrdinal(t *testing.T) {
	cases := map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 31: "31st"}
	for in, want := range cases {
		if got := ordinal(in); got != want {
			t.Errorf("ordinal(%d) = %q, want %q", in, got, want)
		}
	}
}
