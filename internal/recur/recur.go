// Package recur translates Actual's RecurConfig into the English repeat rule
// OpenTodo stores in task.recurrence ("every 2 weeks on saturday", "every last
// friday", "every 3 days", ...).
//
// The translation is intentionally one-way: Actual owns scheduling, OpenTodo
// owns completion. When a rule has no exact OpenTodo equivalent the closest
// lossless-enough phrase is chosen and a warning is returned; the next sync
// still aligns the task's due date with Actual, so the task keeps firing on
// the right day.
package recur

import (
	"fmt"
	"strings"
	"time"

	"github.com/jeffjadulco/actual-opentodo-sync/internal/actual"
)

var weekdays = map[string]string{
	"MO": "monday",
	"TU": "tuesday",
	"WE": "wednesday",
	"TH": "thursday",
	"FR": "friday",
	"SA": "saturday",
	"SU": "sunday",
}

// ToRule converts a schedule date into an OpenTodo rule. due is the current
// occurrence date (YYYY-MM-DD) and anchors weekly/monthly rules that only have
// an interval. It returns an empty rule for one-off schedules.
func ToRule(date actual.ScheduleDate, due string) (rule string, warnings []string) {
	if !date.IsRecurring() {
		return "", nil
	}
	cfg := date.Recurring
	freq := strings.ToLower(strings.TrimSpace(cfg.Frequency))
	interval := cfg.Interval
	if interval < 1 {
		interval = 1
	}

	var base string
	switch freq {
	case "daily":
		base = intervalPhrase(interval, "day", "days")
	case "weekly":
		base = weeklyPhrase(cfg, interval, due, &warnings)
	case "monthly":
		base = monthlyPhrase(cfg, interval, &warnings)
	case "yearly":
		base = intervalPhrase(interval, "year", "years")
	default:
		warnings = append(warnings, fmt.Sprintf("unknown schedule frequency %q; using a monthly rule", cfg.Frequency))
		base = "every month"
	}

	if cfg.SkipWeekend {
		warnings = append(warnings, "Actual moves weekend occurrences; OpenTodo rules cannot express that, so due dates are realigned on every sync")
	}

	end := endSuffix(cfg, &warnings)
	if end != "" {
		return base + end, warnings
	}
	return base, warnings
}

func endSuffix(cfg actual.RecurConfig, warnings *[]string) string {
	switch cfg.EndMode {
	case "after_n_occurrences":
		if cfg.EndOccurrences == 1 {
			return " for 1 time"
		}
		if cfg.EndOccurrences > 0 {
			return fmt.Sprintf(" for %d times", cfg.EndOccurrences)
		}
	case "on_date":
		if cfg.EndDate != "" {
			return " until " + cfg.EndDate
		}
	case "", "never":
	}
	return ""
}

func intervalPhrase(interval int, singular, plural string) string {
	if interval <= 1 {
		return "every " + singular
	}
	return fmt.Sprintf("every %d %s", interval, plural)
}

// weeklyPhrase: Actual weekly schedules always fall on the start date's
// weekday, so an interval of one becomes "every saturday" and a larger
// interval becomes "every N weeks" (which OpenTodo anchors on the due date).
func weeklyPhrase(cfg actual.RecurConfig, interval int, due string, warnings *[]string) string {
	anchor := due
	if anchor == "" {
		anchor = cfg.Start
	}
	wd, err := weekdayName(anchor)
	if err != nil {
		*warnings = append(*warnings, "could not read the weekly anchor date; using a plain weekly rule")
		return intervalPhrase(interval, "week", "weeks")
	}
	if interval == 1 {
		return "every " + wd
	}
	return fmt.Sprintf("every %d weeks", interval)
}

func monthlyPhrase(cfg actual.RecurConfig, interval int, warnings *[]string) string {
	days, names := splitPatterns(cfg.Patterns)

	switch {
	case len(days) == 1 && len(names) == 0 && interval == 1:
		if days[0] == -1 {
			return "every last day"
		}
		if days[0] >= 1 && days[0] <= 31 {
			return "every " + ordinal(days[0])
		}
		*warnings = append(*warnings, fmt.Sprintf("unsupported day-of-month pattern %d; using a monthly rule", days[0]))
		return "every month"

	case len(names) == 1 && len(days) == 0 && interval == 1:
		wd, ok := weekdays[strings.ToUpper(names[0].Type)]
		if !ok {
			*warnings = append(*warnings, fmt.Sprintf("unsupported weekday pattern %q; using a monthly rule", names[0].Type))
			return "every month"
		}
		if names[0].Value == -1 {
			return "every last " + wd
		}
		if names[0].Value >= 1 && names[0].Value <= 4 {
			return fmt.Sprintf("every %s %s", ordinal(names[0].Value), wd)
		}
		*warnings = append(*warnings, fmt.Sprintf("unsupported weekday ordinal %d; using a monthly rule", names[0].Value))
		return "every month"
	}

	// OpenTodo cannot express several days per month, a combination of a
	// day-of-month and a weekday, or a monthly interval with patterns. Keep the
	// cadence and let the due date carry the exact day.
	if len(days)+len(names) > 0 && interval > 1 {
		*warnings = append(*warnings, "OpenTodo cannot combine a monthly interval with day patterns; using the due date's day")
	}
	if len(days)+len(names) > 1 {
		*warnings = append(*warnings, "OpenTodo supports one day per month here; using the due date's day")
	}
	return intervalPhrase(interval, "month", "months")
}

func splitPatterns(patterns []actual.Pattern) (days []int, names []actual.Pattern) {
	for _, p := range patterns {
		if strings.EqualFold(p.Type, "day") {
			days = append(days, p.Value)
			continue
		}
		names = append(names, p)
	}
	return days, names
}

func weekdayName(ymd string) (string, error) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(ymd))
	if err != nil {
		return "", err
	}
	return strings.ToLower(t.Weekday().String()), nil
}

func ordinal(n int) string {
	switch {
	case n%100 >= 11 && n%100 <= 13:
		return fmt.Sprintf("%dth", n)
	case n%10 == 1:
		return fmt.Sprintf("%dst", n)
	case n%10 == 2:
		return fmt.Sprintf("%dnd", n)
	case n%10 == 3:
		return fmt.Sprintf("%drd", n)
	default:
		return fmt.Sprintf("%dth", n)
	}
}
