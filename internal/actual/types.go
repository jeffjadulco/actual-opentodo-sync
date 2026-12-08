// Package actual talks to an Actual Budget server through the official
// @actual-app/api Node package. Actual deliberately exposes no HTTP API for
// budget data, so a small helper process (helper/actual-api.mjs) owns that
// dependency and this package speaks JSON lines to it.
package actual

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Pattern is one element of a RecurConfig's patterns list. Type is a weekday
// abbreviation (MO, TU, ...) or "day" for a day of the month.
type Pattern struct {
	Value int    `json:"value"`
	Type  string `json:"type"`
}

// RecurConfig mirrors Actual's RecurConfig. Frequency is daily, weekly,
// monthly or yearly; monthly patterns carry either day-of-month values
// (-1 means "last day") or weekday ordinals (-1 means "last").
type RecurConfig struct {
	Frequency        string    `json:"frequency"`
	Interval         int       `json:"interval"`
	Patterns         []Pattern `json:"patterns"`
	SkipWeekend      bool      `json:"skipWeekend"`
	Start            string    `json:"start"`
	EndMode          string    `json:"endMode"`
	EndOccurrences   int       `json:"endOccurrences"`
	EndDate          string    `json:"endDate"`
	WeekendSolveMode string    `json:"weekendSolveMode"`
}

// ScheduleDate is a schedule's date field, which is a RecurConfig for
// recurring schedules and a plain "YYYY-MM-DD" string for one-off schedules.
type ScheduleDate struct {
	Recurring RecurConfig
	OneTime   string
	isString  bool
}

// UnmarshalJSON accepts both shapes Actual returns.
func (d *ScheduleDate) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*d = ScheduleDate{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*d = ScheduleDate{OneTime: s, isString: true}
		return nil
	}
	var cfg RecurConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return err
	}
	*d = ScheduleDate{Recurring: cfg}
	return nil
}

// MarshalJSON round-trips the original shape, which keeps test fixtures and
// logs readable.
func (d ScheduleDate) MarshalJSON() ([]byte, error) {
	if d.isString {
		return json.Marshal(d.OneTime)
	}
	return json.Marshal(d.Recurring)
}

// IsRecurring reports whether the schedule repeats.
func (d ScheduleDate) IsRecurring() bool {
	return !d.isString && strings.TrimSpace(d.Recurring.Frequency) != ""
}

// Schedule is the external APIScheduleEntity plus display names resolved by the
// helper.
type Schedule struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Rule             string          `json:"rule"`
	NextDate         string          `json:"next_date"`
	Completed        bool            `json:"completed"`
	PostsTransaction bool            `json:"posts_transaction"`
	Payee            string          `json:"payee"`
	Account          string          `json:"account"`
	Amount           json.RawMessage `json:"amount"`
	AmountOp         string          `json:"amountOp"`
	Date             ScheduleDate    `json:"date"`

	PayeeName   string `json:"payee_name,omitempty"`
	AccountName string `json:"account_name,omitempty"`
}

// Snapshot is everything one sync run needs to read from Actual.
type Snapshot struct {
	Schedules    []Schedule       `json:"schedules"`
	Transactions []TransactionRef `json:"transactions"`
	ServerTime   string           `json:"server_time,omitempty"`
}

// TransactionRef is the small part of a transaction the sync cares about.
type TransactionRef struct {
	ID       string `json:"id"`
	Account  string `json:"account"`
	Schedule string `json:"schedule"`
	Date     string `json:"date"`
	Amount   int64  `json:"amount"`
	Payee    string `json:"payee"`
}

// PostItem asks the helper to post one scheduled transaction.
type PostItem struct {
	ID   string `json:"id"`
	Date string `json:"date"`
}

// PostError reports one failed post.
type PostError struct {
	ID      string `json:"id"`
	Message string `json:"message"`
}

// PostResult carries the outcome of posting, including the schedules after the
// helper synced, so the caller can align OpenTodo in the same run.
type PostResult struct {
	Posted    []string    `json:"posted"`
	Errors    []PostError `json:"errors"`
	Schedules []Schedule  `json:"schedules"`
}

// PingInfo describes a successful helper connection.
type PingInfo struct {
	ServerVersion string `json:"server_version"`
	BudgetName    string `json:"budget_name"`
	APIVersion    string `json:"api_version"`
}

// AmountValue renders a schedule amount for humans. Actual stores integer
// cents; a range schedule stores {num1,num2}.
func (s Schedule) AmountValue() (string, bool) {
	raw := bytes.TrimSpace(s.Amount)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return formatCents(n), true
	}
	var rng struct {
		Num1 int64 `json:"num1"`
		Num2 int64 `json:"num2"`
	}
	if err := json.Unmarshal(raw, &rng); err == nil {
		return formatCents(rng.Num1) + " to " + formatCents(rng.Num2), true
	}
	return strings.Trim(string(raw), `"`), true
}

func formatCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// DisplayName is the best human label for a schedule.
func (s Schedule) DisplayName() string {
	if strings.TrimSpace(s.Name) != "" {
		return strings.TrimSpace(s.Name)
	}
	if strings.TrimSpace(s.PayeeName) != "" {
		return strings.TrimSpace(s.PayeeName)
	}
	return "Scheduled payment"
}
