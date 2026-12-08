package opentodo

import (
	"encoding/json"
	"time"
)

// Due is a task's due date. OpenTodo treats it as a floating calendar date
// unless Time and TZ are set.
type Due struct {
	Date string `json:"date"`
	Time string `json:"time,omitempty"`
	TZ   string `json:"tz,omitempty"`
}

// Origin records where a task came from. The sync writes the Actual schedule
// id here, which is what makes repeat runs idempotent without local state.
type Origin struct {
	ID       string `json:"id,omitempty"`
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Title    string `json:"title,omitempty"`
	URL      string `json:"url,omitempty"`
}

// Task is the subset of OpenTodo's Task schema the sync uses.
type Task struct {
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	Description    string          `json:"description"`
	CompletedAt    *int64          `json:"completed_at"`
	DeletedAt      *int64          `json:"deleted_at"`
	Due            *Due            `json:"due"`
	Labels         []string        `json:"labels"`
	Recurrence     *string         `json:"recurrence"`
	SeriesID       *string         `json:"series_id"`
	OccurrenceDate *string         `json:"occurrence_date"`
	ProjectID      *string         `json:"project_id"`
	Priority       int             `json:"priority"`
	Origin         json.RawMessage `json:"origin"`
}

// OriginValue decodes origin into an Origin. It returns nil for a missing,
// null, string (encrypted account) or malformed value.
func (t Task) OriginValue() *Origin {
	raw := t.Origin
	if len(raw) == 0 {
		return nil
	}
	var o Origin
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil
	}
	if o.Kind == "" {
		return nil
	}
	return &o
}

// DueDate returns the task's due date, or an empty string.
func (t Task) DueDate() string {
	if t.Due == nil {
		return ""
	}
	return t.Due.Date
}

// IsCompleted reports whether the task or series is completed.
func (t Task) IsCompleted() bool { return t.CompletedAt != nil }

// IsDeleted reports whether the task is a tombstone.
func (t Task) IsDeleted() bool { return t.DeletedAt != nil }

// RecurrenceRule returns the repeat rule, or an empty string.
func (t Task) RecurrenceRule() string {
	if t.Recurrence == nil {
		return ""
	}
	return *t.Recurrence
}

// Label is the subset of OpenTodo's Label schema the sync uses.
type Label struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	DeletedAt *int64 `json:"deleted_at"`
}

// Health is the unauthenticated server health answer.
type Health struct {
	Status   string `json:"status"`
	Version  string `json:"version"`
	AppLogin bool   `json:"app_sign_in"`
}

// Me describes the authenticated account and credential.
type Me struct {
	User struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		Name  string `json:"name"`
	} `json:"user"`
	Auth struct {
		Method string `json:"method"`
		Scope  string `json:"scope"`
	} `json:"auth"`
}

// NowMillis is the timestamp format OpenTodo uses for completed_at.
func NowMillis() int64 { return time.Now().UnixMilli() }
