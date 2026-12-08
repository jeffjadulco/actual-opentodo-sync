// Package syncer reconciles Actual Budget schedules with OpenTodo tasks.
//
// The mapping is one task per schedule:
//   - Actual owns the schedule: title, payee, amount, due date and recurrence
//     are mirrored into OpenTodo (only active schedules, i.e. completed=false).
//   - OpenTodo owns completion: completing the task posts the scheduled
//     transaction in Actual, which advances the schedule.
//   - Actual owns posting: when a transaction linked to the schedule exists for
//     the current occurrence, the OpenTodo task is completed.
//
// No local state is kept. The link is the task's origin field
// (kind=actual-schedule, id=<schedule id>) and the payment label, so any number
// of runs or machines converge on the same result.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jeffjadulco/actual-opentodo-sync/internal/actual"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/opentodo"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/recur"
)

// OriginKind marks tasks owned by this sync. OpenTodo accepts a fixed set of
// origin kinds (url, email, issue, import, obsidian, form); "import" is the
// closest and the provider field keeps it unambiguous.
const OriginKind = "import"

// OriginProvider is written into task.origin.provider. Together with
// OriginKind it identifies tasks owned by this tool.
const OriginProvider = "actual-schedule"

// Early builds wrote a different origin pair. Tasks created by them are still
// adopted instead of being duplicated.
const (
	legacyOriginKind     = "actual-schedule"
	legacyOriginProvider = "actual"
)

// ActualBackend is the slice of Actual the sync needs.
type ActualBackend interface {
	Snapshot(ctx context.Context, from, to string) (actual.Snapshot, error)
	Post(ctx context.Context, items []actual.PostItem) (actual.PostResult, error)
}

// TodoBackend is the slice of OpenTodo the sync needs.
type TodoBackend interface {
	ListTasks(ctx context.Context) ([]opentodo.Task, error)
	ListTasksIncludingDeleted(ctx context.Context) ([]opentodo.Task, error)
	ListLabels(ctx context.Context) ([]opentodo.Label, error)
	EnsureLabel(ctx context.Context, name string) (opentodo.Label, bool, error)
	CreateTask(ctx context.Context, input map[string]any, idempotencyKey string) (opentodo.Task, error)
	UpdateTask(ctx context.Context, id string, fields map[string]any) (opentodo.Task, error)
}

// Options configures one run.
type Options struct {
	Label        string
	ProjectID    string
	ActualURL    string
	LookbackDays int
	DryRun       bool
	PullOnly     bool
	PushOnly     bool
	Logger       *slog.Logger
	Now          func() time.Time
}

// Report is the outcome of one run.
type Report struct {
	ActiveSchedules   int
	InactiveSchedules int
	Created           int
	Updated           int
	Completed         int
	Posted            int
	Closed            int
	Unchanged         int
	Warnings          []string
	Errors            []string
}

// Failed reports whether the run had errors.
func (r Report) Failed() bool { return len(r.Errors) > 0 }

func (r *Report) warnf(format string, args ...any) {
	r.Warnings = append(r.Warnings, fmt.Sprintf(format, args...))
}

func (r *Report) errorf(format string, args ...any) {
	r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
}

// Syncer runs the reconciliation.
type Syncer struct {
	Actual ActualBackend
	Todo   TodoBackend
	Opts   Options
}

// Run performs one full sync.
func (s *Syncer) Run(ctx context.Context) (Report, error) {
	var report Report
	opts := s.Opts

	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.LookbackDays <= 0 {
		opts.LookbackDays = 180
	}
	if opts.Label == "" {
		opts.Label = "payments"
	}
	s.Opts = opts

	todayDate := opts.Now()

	// The payment label is how schedules are recognisable in OpenTodo even
	// before their origin is inspected. In a dry run nothing is created.
	label, labelCreated, err := s.ensureLabel(ctx, &report)
	if err != nil {
		return report, fmt.Errorf("prepare payment label: %w", err)
	}
	if labelCreated && !opts.DryRun {
		opts.Logger.Info("created payment label", "label", label.Name, "id", label.ID)
	}

	tasks, err := s.Todo.ListTasks(ctx)
	if err != nil {
		return report, fmt.Errorf("list OpenTodo tasks: %w", err)
	}

	managed := map[string]*opentodo.Task{}
	for i := range tasks {
		t := &tasks[i]
		if t.IsDeleted() || t.SeriesID != nil {
			continue
		}
		scheduleID := ScheduleIDForTask(t)
		if scheduleID == "" {
			continue
		}
		if existing, ok := managed[scheduleID]; ok {
			// A completed duplicate cannot advance the schedule, so prefer an
			// open one and leave the completed task alone.
			if existing.IsCompleted() && !t.IsCompleted() {
				report.warnf("several OpenTodo tasks point at schedule %s; using open task %s and leaving completed task %s alone", scheduleID, t.ID, existing.ID)
				managed[scheduleID] = t
				continue
			}
			report.warnf("several OpenTodo tasks point at schedule %s; using %s and leaving %s alone", scheduleID, existing.ID, t.ID)
			continue
		}
		managed[scheduleID] = t
	}

	opts.Logger.Debug("loaded OpenTodo tasks", "total", len(tasks), "managed", len(managed))

	// A record is a completed occurrence of a recurring series. Its
	// occurrence_date is the date the user completed, which is the date the
	// transaction must be posted for.
	records := map[string]map[string]opentodo.Task{}
	for i := range tasks {
		t := tasks[i]
		if t.SeriesID == nil || t.OccurrenceDate == nil || t.CompletedAt == nil {
			continue
		}
		byDate, ok := records[*t.SeriesID]
		if !ok {
			byDate = map[string]opentodo.Task{}
			records[*t.SeriesID] = byDate
		}
		byDate[*t.OccurrenceDate] = t
	}

	from, to := s.window(todayDate, tasks)

	snap, err := s.Actual.Snapshot(ctx, from, to)
	if err != nil {
		return report, fmt.Errorf("read Actual schedules: %w", err)
	}

	paid := map[string]map[string]bool{}
	for _, tx := range snap.Transactions {
		if tx.Schedule == "" || tx.Date == "" {
			continue
		}
		if paid[tx.Schedule] == nil {
			paid[tx.Schedule] = map[string]bool{}
		}
		paid[tx.Schedule][tx.Date] = true
	}

	// Index schedules, keeping the ones the helper returned after posting too.
	schedules := map[string]actual.Schedule{}
	var activeOrder []string
	for _, sch := range snap.Schedules {
		schedules[sch.ID] = sch
	}
	for _, sch := range snap.Schedules {
		if !sch.Completed {
			activeOrder = append(activeOrder, sch.ID)
		}
	}
	report.ActiveSchedules = len(activeOrder)
	report.InactiveSchedules = len(snap.Schedules) - len(activeOrder)

	// Phase 1: mirror active schedules into OpenTodo.
	for _, id := range activeOrder {
		sch := schedules[id]
		if err := s.mirror(ctx, sch, managed, label, &report); err != nil {
			report.errorf("schedule %s (%s): %v", id, sch.DisplayName(), err)
		}
	}

	// Phase 2: complete tasks whose current occurrence was already posted in
	// Actual. This is skipped in a push-only run.
	if !opts.PushOnly {
		for _, id := range activeOrder {
			t := managed[id]
			if t == nil || t.IsCompleted() {
				continue
			}
			due := t.DueDate()
			if due == "" || !paid[id][due] {
				continue
			}
			if err := s.completeTask(ctx, t, "transaction already posted in Actual", &report); err != nil {
				report.errorf("schedule %s: complete task: %v", id, err)
				continue
			}
			report.Completed++
		}
	}

	// Phase 3: post transactions for occurrences completed in OpenTodo.
	if !opts.PullOnly {
		if err := s.pushCompleted(ctx, activeOrder, schedules, managed, records, paid, &report); err != nil {
			report.errorf("post scheduled transactions: %v", err)
		}
	}

	// Phase 4: align due dates and mirrored fields with the (possibly advanced)
	// schedule state.
	for _, id := range activeOrder {
		sch, ok := schedules[id]
		if !ok {
			continue
		}
		t := managed[id]
		if t == nil || t.IsCompleted() {
			continue
		}
		if err := s.align(ctx, sch, t, records, &report); err != nil {
			report.errorf("schedule %s (%s): align task: %v", id, sch.DisplayName(), err)
		}
	}

	// Phase 5: schedules that are no longer active must not stay open.
	if !opts.PushOnly {
		for id, t := range managed {
			sch, known := schedules[id]
			if known && !sch.Completed {
				continue
			}
			if t.IsCompleted() {
				continue
			}
			reason := "schedule was removed from Actual"
			if known {
				reason = "schedule is completed in Actual"
			}
			if err := s.closeTask(ctx, t, reason, &report); err != nil {
				report.errorf("schedule %s: close task: %v", id, err)
				continue
			}
			report.Closed++
		}
	}

	sort.Strings(report.Warnings)
	sort.Strings(report.Errors)
	return report, nil
}

func (s *Syncer) ensureLabel(ctx context.Context, report *Report) (opentodo.Label, bool, error) {
	// A dry run must not create anything, so it only looks the label up.
	if s.Opts.DryRun {
		labels, err := s.Todo.ListLabels(ctx)
		if err != nil {
			return opentodo.Label{}, false, err
		}
		for _, l := range labels {
			if strings.EqualFold(l.Name, s.Opts.Label) && l.DeletedAt == nil {
				return l, false, nil
			}
		}
		report.warnf("dry run: label %q does not exist yet; it would be created", s.Opts.Label)
		return opentodo.Label{ID: "dry-run-label", Name: s.Opts.Label}, false, nil
	}

	label, created, err := s.Todo.EnsureLabel(ctx, s.Opts.Label)
	if err != nil {
		return opentodo.Label{}, false, err
	}
	return label, created, nil
}

func (s *Syncer) mirror(ctx context.Context, sch actual.Schedule, managed map[string]*opentodo.Task, label opentodo.Label, report *Report) error {
	title := sch.DisplayName()
	description := s.describe(sch)
	rule, warnings := recur.ToRule(sch.Date, sch.NextDate)
	for _, w := range warnings {
		report.warnf("schedule %s: %s", sch.ID, w)
	}

	t := managed[sch.ID]
	if t == nil {
		if s.Opts.PushOnly {
			return nil
		}
		input := map[string]any{
			"title":       title,
			"description": description,
			"labels":      []string{label.ID},
			"origin":      s.origin(sch, title),
		}
		if sch.NextDate != "" {
			input["due"] = opentodo.Due{Date: sch.NextDate}
		}
		if rule != "" {
			input["recurrence"] = rule
		}
		if s.Opts.ProjectID != "" {
			input["project_id"] = s.Opts.ProjectID
		}
		if s.Opts.DryRun {
			report.Created++
			s.Opts.Logger.Info("would create task", "schedule", sch.ID, "title", title, "due", sch.NextDate, "recurrence", rule)
			return nil
		}
		return s.createOrRecover(ctx, sch, input, managed, title, description, rule, label, report)
	}
	return s.applyExisting(ctx, sch, t, title, description, rule, label, report)
}

// createOrRecover creates the task under the deterministic idempotency key. A
// conflict means the task exists but the normal listing missed it (it is in the
// Trash, it was written by an older build with another origin shape, or the
// other instance created it after this run listed tasks). The old key cannot be
// reused for changed content, so recover by adopting or restoring that task.
func (s *Syncer) createOrRecover(ctx context.Context, sch actual.Schedule, input map[string]any, managed map[string]*opentodo.Task, title, description, rule string, label opentodo.Label, report *Report) error {
	created, err := s.Todo.CreateTask(ctx, input, taskKey(sch.ID))
	if err == nil {
		return s.adoptCreated(ctx, sch, created, managed, title, description, rule, label, report)
	}
	if !isIdempotencyConflict(err) {
		return fmt.Errorf("create task: %w", err)
	}

	report.warnf("schedule %s: OpenTodo reports the idempotency key is already taken; looking for the existing task", sch.ID)
	found, listErr := s.findTaskIncludingDeleted(ctx, sch.ID)
	if listErr != nil {
		return fmt.Errorf("create task: %w (listing tasks including the Trash failed: %v)", err, listErr)
	}
	if found != nil {
		return s.adoptFound(ctx, sch, found, managed, title, description, rule, label, report)
	}

	// The key belongs to an entity that is not visible even in the Trash: it
	// was purged. A new key can never collide with the other instance because
	// the recovery keys are deterministic too.
	for n := 2; n <= maxRecoveryKeys; n++ {
		key := recoveryKey(sch.ID, n)
		created, createErr := s.Todo.CreateTask(ctx, input, key)
		if createErr == nil {
			s.Opts.Logger.Info("created task with a recovery key", "schedule", sch.ID, "key", key)
			return s.adoptCreated(ctx, sch, created, managed, title, description, rule, label, report)
		}
		if !isIdempotencyConflict(createErr) {
			return fmt.Errorf("create task with recovery key %q: %w", key, createErr)
		}
		found, listErr = s.findTaskIncludingDeleted(ctx, sch.ID)
		if listErr != nil {
			return fmt.Errorf("create task with recovery key %q: %w (listing tasks including the Trash failed: %v)", key, createErr, listErr)
		}
		if found != nil {
			return s.adoptFound(ctx, sch, found, managed, title, description, rule, label, report)
		}
	}

	return fmt.Errorf("create task: every idempotency key for schedule %s is taken but no matching task is visible, even in the Trash; purge the old task first", sch.ID)
}

// adoptCreated handles the result of a successful create. A 200 replay can
// return a tombstone or an entity edited since its creation, so restore and
// align it instead of assuming the input was stored verbatim.
func (s *Syncer) adoptCreated(ctx context.Context, sch actual.Schedule, created opentodo.Task, managed map[string]*opentodo.Task, title, description, rule string, label opentodo.Label, report *Report) error {
	if created.IsDeleted() {
		restored, err := s.restoreTask(ctx, created.ID)
		if err != nil {
			return fmt.Errorf("restore trashed task %s: %w", created.ID, err)
		}
		created = restored
		report.warnf("schedule %s: restored trashed task %s", sch.ID, created.ID)
		s.Opts.Logger.Info("restored task", "schedule", sch.ID, "task", created.ID)
	} else {
		report.Created++
		s.Opts.Logger.Info("created task", "schedule", sch.ID, "task", created.ID, "title", title, "due", sch.NextDate, "recurrence", rule)
	}
	managed[sch.ID] = &created
	return s.applyExisting(ctx, sch, &created, title, description, rule, label, report)
}

// adoptFound restores (when needed) and adopts the task the key belongs to.
func (s *Syncer) adoptFound(ctx context.Context, sch actual.Schedule, found *opentodo.Task, managed map[string]*opentodo.Task, title, description, rule string, label opentodo.Label, report *Report) error {
	if found.IsDeleted() {
		restored, err := s.restoreTask(ctx, found.ID)
		if err != nil {
			return fmt.Errorf("restore trashed task %s: %w", found.ID, err)
		}
		found = &restored
		report.warnf("schedule %s: restored trashed task %s", sch.ID, found.ID)
	} else {
		report.warnf("schedule %s: adopted existing task %s", sch.ID, found.ID)
	}
	managed[sch.ID] = found
	return s.applyExisting(ctx, sch, found, title, description, rule, label, report)
}

func (s *Syncer) restoreTask(ctx context.Context, id string) (opentodo.Task, error) {
	return s.Todo.UpdateTask(ctx, id, map[string]any{"deleted_at": nil})
}

func (s *Syncer) findTaskIncludingDeleted(ctx context.Context, scheduleID string) (*opentodo.Task, error) {
	all, err := s.Todo.ListTasksIncludingDeleted(ctx)
	if err != nil {
		return nil, err
	}
	return pickTaskForSchedule(all, scheduleID), nil
}

// pickTaskForSchedule prefers an open task over a completed one and a completed
// one over a tombstone, so recovery restores only when nothing is live.
func pickTaskForSchedule(tasks []opentodo.Task, scheduleID string) *opentodo.Task {
	var open, completed, deleted *opentodo.Task
	for i := range tasks {
		t := &tasks[i]
		if ScheduleIDForTask(t) != scheduleID {
			continue
		}
		switch {
		case t.IsDeleted():
			if deleted == nil {
				deleted = t
			}
		case t.IsCompleted():
			if completed == nil {
				completed = t
			}
		default:
			if open == nil {
				open = t
			}
		}
	}
	switch {
	case open != nil:
		return open
	case completed != nil:
		return completed
	default:
		return deleted
	}
}

func isIdempotencyConflict(err error) bool {
	var apiErr *opentodo.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "idempotency_conflict"
}

// maxRecoveryKeys bounds the deterministic fallback keys -recovery-2 .. -4.
const maxRecoveryKeys = 4

func taskKey(scheduleID string) string {
	return "actual-schedule-" + scheduleID
}

func recoveryKey(scheduleID string, n int) string {
	return fmt.Sprintf("%s-recovery-%d", taskKey(scheduleID), n)
}

func (s *Syncer) applyExisting(ctx context.Context, sch actual.Schedule, t *opentodo.Task, title, description, rule string, label opentodo.Label, report *Report) error {
	fields := map[string]any{}
	if t.Title != title {
		fields["title"] = title
	}
	if t.Description != description {
		fields["description"] = description
	}
	if t.RecurrenceRule() != rule {
		if rule == "" {
			fields["recurrence"] = nil
		} else {
			fields["recurrence"] = rule
		}
	}
	if !hasLabel(t.Labels, label.ID) {
		fields["labels"] = append(append([]string{}, t.Labels...), label.ID)
	}
	// Compare identity fields only: two machines may legitimately record a
	// different Actual URL or title in origin, and rewriting it every run would
	// make them fight over the field. Legacy origins are upgraded here.
	if origin := t.OriginValue(); origin == nil || origin.ID != sch.ID ||
		!strings.EqualFold(origin.Kind, OriginKind) || !strings.EqualFold(origin.Provider, OriginProvider) {
		fields["origin"] = s.origin(sch, title)
	}
	if len(fields) == 0 {
		report.Unchanged++
		return nil
	}

	if s.Opts.DryRun {
		report.Updated++
		s.Opts.Logger.Info("would update task", "schedule", sch.ID, "task", t.ID, "fields", keys(fields))
		return nil
	}
	updated, err := s.Todo.UpdateTask(ctx, t.ID, fields)
	if err != nil {
		return fmt.Errorf("update task: %w", err)
	}
	*t = updated
	report.Updated++
	s.Opts.Logger.Info("updated task", "schedule", sch.ID, "task", t.ID, "fields", keys(fields))
	return nil
}

// ScheduleIDForTask returns the Actual schedule id a task is linked to, or ""
// when the task is not managed by this sync. It accepts the current origin
// pair, the pair written by early builds, and the deterministic
// "Schedule ID: <id>" description line every version wrote, so a task from an
// older build or an unknown origin format is adopted instead of duplicated.
func ScheduleIDForTask(t *opentodo.Task) string {
	if origin := t.OriginValue(); origin != nil && origin.ID != "" {
		if strings.EqualFold(origin.Kind, OriginKind) && strings.EqualFold(origin.Provider, OriginProvider) {
			return origin.ID
		}
		if strings.EqualFold(origin.Kind, legacyOriginKind) &&
			(origin.Provider == "" || strings.EqualFold(origin.Provider, legacyOriginProvider)) {
			return origin.ID
		}
	}
	for _, line := range strings.Split(t.Description, "\n") {
		line = strings.TrimSpace(line)
		if id, ok := strings.CutPrefix(line, "Schedule ID: "); ok {
			if id = strings.TrimSpace(id); id != "" {
				return id
			}
		}
	}
	return ""
}

// pushCompleted posts the transactions for occurrences the user completed in
// OpenTodo. It loops because posting one occurrence advances next_date to the
// date of the next completed record.
func (s *Syncer) pushCompleted(
	ctx context.Context,
	order []string,
	schedules map[string]actual.Schedule,
	managed map[string]*opentodo.Task,
	records map[string]map[string]opentodo.Task,
	paid map[string]map[string]bool,
	report *Report,
) error {
	attempted := map[string]map[string]bool{}
	for round := 0; round < 5; round++ {
		var items []actual.PostItem
		for _, id := range order {
			sch := schedules[id]
			t := managed[id]
			if t == nil {
				continue
			}
			next := sch.NextDate
			if next == "" {
				continue
			}
			_, hasRecord := records[t.ID][next]
			// A recurring completion leaves an occurrence record; a one-off
			// task simply becomes completed. Both mean "this occurrence was
			// paid in OpenTodo", so either triggers a post.
			if !hasRecord && !t.IsCompleted() {
				continue
			}
			if paid[id][next] || attempted[id][next] {
				continue
			}
			if sch.Account == "" {
				report.warnf("schedule %s has no account in Actual, so its transaction cannot be posted", id)
				continue
			}
			if s.Opts.DryRun {
				report.Posted++
				report.warnf("dry run: would post transaction for schedule %s on %s", id, next)
				continue
			}
			if attempted[id] == nil {
				attempted[id] = map[string]bool{}
			}
			attempted[id][next] = true
			items = append(items, actual.PostItem{ID: id, Date: next})
		}
		if len(items) == 0 {
			return nil
		}
		if s.Opts.DryRun {
			return nil
		}

		result, err := s.Actual.Post(ctx, items)
		if err != nil {
			return err
		}
		for _, p := range result.Posted {
			report.Posted++
			if paid[p] == nil {
				paid[p] = map[string]bool{}
			}
			paid[p][schedules[p].NextDate] = true
			s.Opts.Logger.Info("posted scheduled transaction", "schedule", p, "date", schedules[p].NextDate)
		}
		for _, e := range result.Errors {
			report.errorf("schedule %s: post transaction: %s", e.ID, e.Message)
		}
		for _, updated := range result.Schedules {
			if old, ok := schedules[updated.ID]; ok {
				old.NextDate = updated.NextDate
				old.Completed = updated.Completed
				schedules[updated.ID] = old
			}
		}
		if len(result.Posted) == 0 {
			return nil
		}
	}
	return nil
}

func (s *Syncer) align(ctx context.Context, sch actual.Schedule, t *opentodo.Task, records map[string]map[string]opentodo.Task, report *Report) error {
	if sch.NextDate == "" {
		return nil
	}
	if t.DueDate() == sch.NextDate {
		return nil
	}
	if s.Opts.PushOnly {
		return nil
	}
	// A completed occurrence still waiting for its transaction keeps the date
	// OpenTodo moved it to. Moving the series back would either fail with
	// series_date_taken or show a paid occurrence as due again.
	if _, pending := records[t.ID][sch.NextDate]; pending {
		s.Opts.Logger.Debug("keeping task date: occurrence completed but not posted yet", "task", t.ID, "date", sch.NextDate)
		return nil
	}

	fields := map[string]any{"due": opentodo.Due{Date: sch.NextDate}}
	if s.Opts.DryRun {
		report.Updated++
		s.Opts.Logger.Info("would move task", "schedule", sch.ID, "task", t.ID, "from", t.DueDate(), "to", sch.NextDate)
		return nil
	}
	from := t.DueDate()
	updated, err := s.Todo.UpdateTask(ctx, t.ID, fields)
	if err != nil {
		return fmt.Errorf("move task to %s: %w", sch.NextDate, err)
	}
	*t = updated
	report.Updated++
	s.Opts.Logger.Info("moved task", "schedule", sch.ID, "task", t.ID, "from", from, "to", sch.NextDate)
	return nil
}

func (s *Syncer) completeTask(ctx context.Context, t *opentodo.Task, reason string, report *Report) error {
	if s.Opts.DryRun {
		report.warnf("dry run: would complete task %s (%s)", t.ID, reason)
		return nil
	}
	fields := map[string]any{"completed_at": opentodo.NowMillis()}
	updated, err := s.Todo.UpdateTask(ctx, t.ID, fields)
	if err != nil {
		return err
	}
	*t = updated
	s.Opts.Logger.Info("completed task", "task", t.ID, "reason", reason)
	return nil
}

func (s *Syncer) closeTask(ctx context.Context, t *opentodo.Task, reason string, report *Report) error {
	if s.Opts.DryRun {
		report.warnf("dry run: would close task %s (%s)", t.ID, reason)
		return nil
	}
	// A recurring task cannot simply be completed: OpenTodo would record one
	// occurrence and move it on. Clearing the rule first ends the series, so
	// the completion closes the task for good.
	if t.RecurrenceRule() != "" {
		updated, err := s.Todo.UpdateTask(ctx, t.ID, map[string]any{"recurrence": nil})
		if err != nil {
			return fmt.Errorf("clear recurrence: %w", err)
		}
		*t = updated
	}
	updated, err := s.Todo.UpdateTask(ctx, t.ID, map[string]any{"completed_at": opentodo.NowMillis()})
	if err != nil {
		return err
	}
	*t = updated
	s.Opts.Logger.Info("closed task", "task", t.ID, "reason", reason)
	return nil
}

func (s *Syncer) origin(sch actual.Schedule, title string) opentodo.Origin {
	return opentodo.Origin{
		ID:       sch.ID,
		Kind:     OriginKind,
		Provider: OriginProvider,
		Title:    title,
		URL:      s.Opts.ActualURL,
	}
}

func (s *Syncer) describe(sch actual.Schedule) string {
	var b strings.Builder
	b.WriteString("Scheduled payment synced from Actual Budget.\n")
	if name := strings.TrimSpace(sch.Name); name != "" {
		fmt.Fprintf(&b, "Schedule: %s\n", name)
	}
	if sch.PayeeName != "" {
		fmt.Fprintf(&b, "Payee: %s\n", sch.PayeeName)
	}
	if sch.AccountName != "" {
		fmt.Fprintf(&b, "Account: %s\n", sch.AccountName)
	}
	if amount, ok := sch.AmountValue(); ok {
		fmt.Fprintf(&b, "Amount: %s\n", amount)
	}
	fmt.Fprintf(&b, "Schedule ID: %s\n", sch.ID)
	b.WriteString("Completing this task posts the transaction in Actual Budget.")
	return b.String()
}

func (s *Syncer) window(today time.Time, tasks []opentodo.Task) (string, string) {
	from := today.AddDate(0, 0, -s.Opts.LookbackDays)
	to := today.AddDate(0, 0, 62)

	consider := func(ymd string) {
		day, err := time.Parse(time.DateOnly, ymd)
		if err != nil {
			return
		}
		if day.Before(from) {
			from = day.AddDate(0, 0, -7)
		}
		if day.After(to) {
			to = day.AddDate(0, 0, 7)
		}
	}
	for _, t := range tasks {
		consider(t.DueDate())
		if t.OccurrenceDate != nil {
			consider(*t.OccurrenceDate)
		}
	}
	return from.Format(time.DateOnly), to.Format(time.DateOnly)
}

func hasLabel(labels []string, id string) bool {
	if id == "" {
		return true
	}
	for _, l := range labels {
		if l == id {
			return true
		}
	}
	return false
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
