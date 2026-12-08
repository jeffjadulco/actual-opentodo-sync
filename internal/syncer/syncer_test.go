package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffjadulco/actual-opentodo-sync/internal/actual"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/opentodo"
)

// fakeTodo is an in-memory OpenTodo that mimics the REST shapes closely
// enough to exercise the sync (JSON round-trips included). It is safe for the
// two-instance concurrency test.
type fakeTodo struct {
	mu           sync.Mutex
	tasks        []opentodo.Task
	labels       []opentodo.Label
	creates      int
	updates      int
	createCalls  int
	updateCalls  int
	nextID       int
	keyToID      map[string]string
	keyToContent map[string]string
	poisoned     map[string]bool
	patchLog     []map[string]any
}

func newFakeTodo() *fakeTodo {
	return &fakeTodo{
		keyToID:      map[string]string{},
		keyToContent: map[string]string{},
		poisoned:     map[string]bool{},
	}
}

func (f *fakeTodo) ListTasks(context.Context) ([]opentodo.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []opentodo.Task
	for _, t := range f.tasks {
		if !t.IsDeleted() {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeTodo) ListTasksIncludingDeleted(context.Context) ([]opentodo.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]opentodo.Task(nil), f.tasks...), nil
}

func (f *fakeTodo) ListLabels(context.Context) ([]opentodo.Label, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]opentodo.Label(nil), f.labels...), nil
}

func (f *fakeTodo) EnsureLabel(_ context.Context, name string) (opentodo.Label, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.labels {
		if l.Name == name {
			return l, false, nil
		}
	}
	l := opentodo.Label{ID: fmt.Sprintf("label-%d", len(f.labels)+1), Name: name}
	f.labels = append(f.labels, l)
	return l, true, nil
}

func (f *fakeTodo) CreateTask(_ context.Context, input map[string]any, key string) (opentodo.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.poisoned[key] {
		return opentodo.Task{}, apiConflict()
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return opentodo.Task{}, err
	}
	if key != "" {
		if id, ok := f.keyToID[key]; ok {
			if f.keyToContent[key] != string(raw) {
				return opentodo.Task{}, apiConflict()
			}
			for _, t := range f.tasks {
				if t.ID == id {
					return t, nil
				}
			}
		}
	}
	var task opentodo.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return opentodo.Task{}, err
	}
	f.nextID++
	task.ID = fmt.Sprintf("task-%d", f.nextID)
	f.tasks = append(f.tasks, task)
	f.creates++
	if key != "" {
		f.keyToID[key] = task.ID
		f.keyToContent[key] = string(raw)
	}
	return task, nil
}

func apiConflict() *opentodo.APIError {
	return &opentodo.APIError{
		Status:  409,
		Code:    "idempotency_conflict",
		Message: "this Idempotency-Key was already used for a create with different content",
	}
}

func (f *fakeTodo) UpdateTask(_ context.Context, id string, fields map[string]any) (opentodo.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls++
	f.patchLog = append(f.patchLog, fields)
	idx := -1
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return opentodo.Task{}, fmt.Errorf("task %s not found", id)
	}
	raw, err := json.Marshal(f.tasks[idx])
	if err != nil {
		return opentodo.Task{}, err
	}
	var merged map[string]any
	if err := json.Unmarshal(raw, &merged); err != nil {
		return opentodo.Task{}, err
	}
	for k, v := range fields {
		merged[k] = v
	}
	raw, err = json.Marshal(merged)
	if err != nil {
		return opentodo.Task{}, err
	}
	var updated opentodo.Task
	if err := json.Unmarshal(raw, &updated); err != nil {
		return opentodo.Task{}, err
	}

	// Emulate OpenTodo's series semantics: completing a recurring task records
	// the occurrence and advances the series instead of closing it.
	if _, completing := fields["completed_at"]; completing && f.tasks[idx].RecurrenceRule() != "" && updated.RecurrenceRule() != "" {
		occurrence := f.tasks[idx].DueDate()
		now := updated.CompletedAt
		if now == nil {
			zero := int64(1_765_000_000_000)
			now = &zero
		}
		seriesID := updated.ID
		record := opentodo.Task{
			ID:             fmt.Sprintf("record-%s-%s", seriesID, occurrence),
			SeriesID:       &seriesID,
			OccurrenceDate: &occurrence,
			CompletedAt:    now,
			Due:            &opentodo.Due{Date: occurrence},
		}
		updated.CompletedAt = nil
		if due, err := time.Parse(time.DateOnly, occurrence); err == nil {
			advanced := due.AddDate(0, 0, 1).Format(time.DateOnly)
			updated.Due = &opentodo.Due{Date: advanced}
		}
		f.tasks = append(f.tasks, record)
	}

	f.tasks[idx] = updated
	f.updates++
	return updated, nil
}

func (f *fakeTodo) find(id string) *opentodo.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			return &f.tasks[i]
		}
	}
	return nil
}

// fakeActual serves a mutable snapshot and records posts.
type fakeActual struct {
	schedules    []actual.Schedule
	transactions []actual.TransactionRef
	advanceTo    map[string]string
	posts        []actual.PostItem
	postCalls    int
}

func (f *fakeActual) Snapshot(context.Context, string, string) (actual.Snapshot, error) {
	return actual.Snapshot{Schedules: f.schedules, Transactions: f.transactions}, nil
}

func (f *fakeActual) Post(_ context.Context, items []actual.PostItem) (actual.PostResult, error) {
	f.postCalls++
	f.posts = append(f.posts, items...)
	res := actual.PostResult{}
	for _, item := range items {
		res.Posted = append(res.Posted, item.ID)
		if next, ok := f.advanceTo[item.ID]; ok {
			for i := range f.schedules {
				if f.schedules[i].ID == item.ID {
					f.schedules[i].NextDate = next
				}
			}
		}
	}
	for _, s := range f.schedules {
		res.Schedules = append(res.Schedules, actual.Schedule{ID: s.ID, NextDate: s.NextDate, Completed: s.Completed})
	}
	return res, nil
}

type harness struct {
	todo   *fakeTodo
	actual *fakeActual
	sync   *Syncer
}

func newHarness(t *testing.T, schedules []actual.Schedule) *harness {
	t.Helper()
	h := &harness{
		todo:   newFakeTodo(),
		actual: &fakeActual{schedules: schedules, advanceTo: map[string]string{}},
	}
	h.sync = &Syncer{
		Actual: h.actual,
		Todo:   h.todo,
		Opts: Options{
			Label:        "payments",
			ActualURL:    "http://actual.test:5006",
			LookbackDays: 180,
			Now:          func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) },
		},
	}
	return h
}

func (h *harness) run(t *testing.T) Report {
	t.Helper()
	report, err := h.sync.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	return report
}

func dailySchedule(id string, next string) actual.Schedule {
	return actual.Schedule{
		ID:       id,
		Name:     "Schedule " + id,
		NextDate: next,
		Date: actual.ScheduleDate{Recurring: actual.RecurConfig{
			Frequency: "daily", Interval: 1, Start: next,
		}},
		PayeeName:   "Payee " + id,
		Account:     "acct-1",
		AccountName: "Checking",
		Amount:      json.RawMessage("-1299"),
	}
}

func TestCreatesOnlyActiveSchedules(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	completed := dailySchedule("sched-b", "2026-12-25")
	completed.Completed = true
	oneOff := actual.Schedule{
		ID:       "sched-c",
		Name:     "Insurance",
		NextDate: "2026-12-10",
		Date:     actual.ScheduleDate{OneTime: "2026-12-10"},
	}

	h := newHarness(t, []actual.Schedule{active, completed, oneOff})
	report := h.run(t)

	if report.ActiveSchedules != 2 || report.InactiveSchedules != 1 {
		t.Fatalf("schedule counts = %d active / %d inactive, want 2/1", report.ActiveSchedules, report.InactiveSchedules)
	}
	if report.Created != 2 {
		t.Fatalf("created = %d, want 2 (completed schedule must be skipped)", report.Created)
	}
	if len(h.todo.tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(h.todo.tasks))
	}

	var createdA *opentodo.Task
	for i := range h.todo.tasks {
		if o := h.todo.tasks[i].OriginValue(); o != nil && o.ID == "sched-a" {
			createdA = &h.todo.tasks[i]
		}
	}
	if createdA == nil {
		t.Fatal("task for sched-a not found")
	}
	if createdA.Title != "Schedule sched-a" {
		t.Errorf("title = %q", createdA.Title)
	}
	if createdA.RecurrenceRule() != "every day" {
		t.Errorf("recurrence = %q, want every day", createdA.RecurrenceRule())
	}
	if createdA.DueDate() != "2026-12-01" {
		t.Errorf("due = %q", createdA.DueDate())
	}
	if len(createdA.Labels) != 1 || createdA.Labels[0] != "label-1" {
		t.Errorf("labels = %v, want the payment label", createdA.Labels)
	}
	if createdA.OriginValue().Kind != OriginKind {
		t.Errorf("origin kind = %q", createdA.OriginValue().Kind)
	}

	// Second run must be a no-op.
	before := len(h.todo.tasks)
	report = h.run(t)
	if report.Created != 0 || report.Updated != 0 {
		t.Fatalf("second run created %d and updated %d, want no changes", report.Created, report.Updated)
	}
	if len(h.todo.tasks) != before {
		t.Fatalf("second run changed task count")
	}
}

func TestCompletesTaskWhenActualPosted(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	task := h.todo.find("task-1")
	if task == nil {
		t.Fatal("task-1 missing")
	}

	// Actual posted the 1st and moved the schedule on.
	h.actual.transactions = []actual.TransactionRef{{
		ID: "tx1", Schedule: "sched-a", Date: "2026-12-01", Amount: -1299,
	}}
	h.actual.schedules[0].NextDate = "2026-12-02"

	report := h.run(t)
	if report.Completed != 1 {
		t.Fatalf("completed = %d, want 1", report.Completed)
	}
	if report.Posted != 0 || h.actual.postCalls != 0 {
		t.Fatalf("must not post when Actual already did")
	}
	task = h.todo.find("task-1")
	if task.IsCompleted() {
		t.Fatal("a recurring series stays open after completing one occurrence")
	}
	if task.DueDate() != "2026-12-02" {
		t.Errorf("due = %q, want the advanced schedule date", task.DueDate())
	}
	records := 0
	for _, other := range h.todo.tasks {
		if other.SeriesID != nil && *other.SeriesID == "task-1" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("occurrence records = %d, want 1", records)
	}

	// A later run sees the completed task and does nothing.
	report = h.run(t)
	if report.Completed != 0 || report.Posted != 0 {
		t.Fatalf("idempotent run completed %d / posted %d", report.Completed, report.Posted)
	}
}

func TestPostsWhenTaskCompletedInOpenTodo(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-02")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	completedAt := int64(1_765_000_000_000)
	occurrence := "2026-12-01"
	seriesID := "task-1"
	h.todo.tasks = append(h.todo.tasks, opentodo.Task{
		ID:             "task-1-record-20261201",
		SeriesID:       &seriesID,
		OccurrenceDate: &occurrence,
		CompletedAt:    &completedAt,
		Due:            &opentodo.Due{Date: occurrence},
	})

	// The schedule is now due on the completed occurrence; posting advances it
	// to the date the task already shows.
	h.actual.schedules[0].NextDate = "2026-12-01"
	h.actual.advanceTo["sched-a"] = "2026-12-02"

	report := h.run(t)
	if report.Posted != 1 {
		t.Fatalf("posted = %d, want 1", report.Posted)
	}
	if len(h.actual.posts) != 1 || h.actual.posts[0].ID != "sched-a" || h.actual.posts[0].Date != "2026-12-01" {
		t.Fatalf("posts = %+v", h.actual.posts)
	}
	if report.Completed != 0 {
		t.Fatalf("completed = %d, want 0", report.Completed)
	}
	if task := h.todo.find("task-1"); task.DueDate() != "2026-12-02" {
		t.Errorf("due = %q, want 2026-12-02", task.DueDate())
	}

	// Once the transaction exists, a second run posts nothing.
	h.actual.transactions = []actual.TransactionRef{{
		ID: "tx1", Schedule: "sched-a", Date: "2026-12-01", Amount: -1299,
	}}
	report = h.run(t)
	if report.Posted != 0 || h.actual.postCalls != 1 {
		t.Fatalf("second run posted again (%d posts, %d calls)", report.Posted, h.actual.postCalls)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.sync.Opts.DryRun = true

	report := h.run(t)
	if report.Created != 1 {
		t.Fatalf("dry run planned %d creates, want 1", report.Created)
	}
	if h.todo.createCalls != 0 || h.todo.updateCalls != 0 {
		t.Fatalf("dry run wrote: %d creates, %d updates", h.todo.createCalls, h.todo.updateCalls)
	}
	if len(h.todo.labels) != 0 {
		t.Fatalf("dry run created the label")
	}
	if h.actual.postCalls != 0 {
		t.Fatalf("dry run posted")
	}
	if len(report.Warnings) == 0 {
		t.Fatalf("dry run should explain what it would do")
	}
}

func TestInactiveScheduleClosesTask(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	h.actual.schedules[0].Completed = true
	report := h.run(t)
	if report.Closed != 1 {
		t.Fatalf("closed = %d, want 1", report.Closed)
	}
	task := h.todo.find("task-1")
	if !task.IsCompleted() {
		t.Fatal("task still open")
	}
	if task.RecurrenceRule() != "" {
		t.Fatalf("recurrence = %q, want cleared before completing", task.RecurrenceRule())
	}
}

func TestPostsForCompletedOneOffTask(t *testing.T) {
	oneOff := actual.Schedule{
		ID:       "sched-o",
		Name:     "Insurance",
		NextDate: "2026-12-20",
		Date:     actual.ScheduleDate{OneTime: "2026-12-20"},
		Account:  "acct-1",
	}
	h := newHarness(t, []actual.Schedule{oneOff})
	h.run(t)

	if task := h.todo.find("task-1"); task.RecurrenceRule() != "" {
		t.Fatalf("one-off task has recurrence %q", task.RecurrenceRule())
	}

	// The user ticks the non-recurring task: no occurrence record is written.
	if _, err := h.todo.UpdateTask(context.Background(), "task-1", map[string]any{"completed_at": int64(1_765_000_000_000)}); err != nil {
		t.Fatal(err)
	}
	h.actual.advanceTo["sched-o"] = "2026-12-20"

	report := h.run(t)
	if report.Posted != 1 {
		t.Fatalf("posted = %d, want 1", report.Posted)
	}
	if len(h.actual.posts) != 1 || h.actual.posts[0].ID != "sched-o" {
		t.Fatalf("posts = %+v", h.actual.posts)
	}
}

func TestRecoversTrashedTaskOnIdempotencyConflict(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	task := h.todo.find("task-1")
	deletedAt := int64(1_765_000_000_000)
	task.DeletedAt = &deletedAt
	// Change the schedule so the new create input differs from the stored one:
	// OpenTodo answers 409 because the key was already used for other content.
	h.actual.schedules[0].Name = "Schedule sched-a renamed"

	report := h.run(t)
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want the trashed task restored without a duplicate", len(h.todo.tasks))
	}
	restored := h.todo.find("task-1")
	if restored == nil || restored.IsDeleted() {
		t.Fatalf("task was not restored: %+v", restored)
	}
	if report.Created != 0 {
		t.Fatalf("created = %d, want 0", report.Created)
	}
	if len(report.Warnings) == 0 {
		t.Fatal("expected a recovery warning")
	}
}

func TestRestoresTrashedTaskOnTombstoneReplay(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	task := h.todo.find("task-1")
	deletedAt := int64(1_765_000_000_000)
	task.DeletedAt = &deletedAt

	// The content is unchanged, so the keyed create replays the stored tombstone
	// instead of answering 409. It must still be restored, not duplicated.
	report := h.run(t)
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(h.todo.tasks))
	}
	restored := h.todo.find("task-1")
	if restored == nil || restored.IsDeleted() {
		t.Fatalf("task was not restored: %+v", restored)
	}
	if report.Created != 0 {
		t.Fatalf("created = %d, want 0", report.Created)
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "restored trashed task") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want a restore warning", report.Warnings)
	}
}

func TestCreatesRecoveryKeyWhenPrimaryKeyIsPurged(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.todo.poisoned[taskKey("sched-a")] = true

	report := h.run(t)
	if report.Created != 1 {
		t.Fatalf("created = %d, want 1", report.Created)
	}
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(h.todo.tasks))
	}
	if h.todo.createCalls != 2 {
		t.Fatalf("create calls = %d, want 2 (primary conflict, then recovery key)", h.todo.createCalls)
	}
	if _, ok := h.todo.keyToID[recoveryKey("sched-a", 2)]; !ok {
		t.Fatalf("recovery key %q was not used; keys = %v", recoveryKey("sched-a", 2), h.todo.keyToID)
	}

	// The recovery key is deterministic, and the next run finds the task.
	before := h.todo.createCalls
	second := h.run(t)
	if h.todo.createCalls != before {
		t.Fatalf("second run made %d more create calls", h.todo.createCalls-before)
	}
	if second.Created != 0 {
		t.Fatalf("second run created %d, want 0", second.Created)
	}
}

func TestAdoptsLegacyOriginTask(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.todo.labels = []opentodo.Label{{ID: "label-1", Name: "payments"}}
	raw, err := json.Marshal(opentodo.Origin{
		ID: "sched-a", Kind: "actual-schedule", Provider: "actual", Title: "Schedule sched-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.todo.tasks = []opentodo.Task{{
		ID:     "legacy",
		Title:  "Schedule sched-a",
		Due:    &opentodo.Due{Date: "2026-12-01"},
		Labels: []string{"label-1"},
		Origin: raw,
	}}

	report := h.run(t)
	if h.todo.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0 (the legacy task should be adopted)", h.todo.createCalls)
	}
	legacy := h.todo.find("legacy")
	if legacy == nil {
		t.Fatal("legacy task disappeared")
	}
	if o := legacy.OriginValue(); o == nil || o.Kind != OriginKind || o.Provider != OriginProvider {
		t.Fatalf("origin = %+v, want the current pair", o)
	}
	if report.Updated == 0 {
		t.Fatal("expected the adopted task to be updated")
	}
}

func TestAdoptsTaskByDescriptionMarker(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.todo.labels = []opentodo.Label{{ID: "label-1", Name: "payments"}}
	h.todo.tasks = []opentodo.Task{{
		ID:          "from-notes",
		Title:       "Schedule sched-a",
		Description: "Scheduled payment synced from Actual Budget.\nSchedule ID: sched-a\n",
		Due:         &opentodo.Due{Date: "2026-12-01"},
		Labels:      []string{"label-1"},
	}}

	report := h.run(t)
	if h.todo.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0 (description marker should adopt)", h.todo.createCalls)
	}
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(h.todo.tasks))
	}
	task := h.todo.find("from-notes")
	if o := task.OriginValue(); o == nil || o.ID != "sched-a" || o.Provider != OriginProvider {
		t.Fatalf("origin = %+v, want the current pair", o)
	}
	if report.Updated == 0 {
		t.Fatal("expected the adopted task to be updated")
	}
}

func TestPrefersOpenDuplicateOverCompleted(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	open := *h.todo.find("task-1")
	completedAt := int64(1_765_000_000_000)
	done := open
	done.ID = "task-done"
	done.CompletedAt = &completedAt
	// Put the completed duplicate first: the sync must still manage the open one.
	h.todo.tasks = []opentodo.Task{done, open}
	h.actual.schedules[0].NextDate = "2026-12-05"

	report := h.run(t)
	if len(h.todo.tasks) != 2 {
		t.Fatalf("tasks = %d, want the two pre-existing duplicates and no new one", len(h.todo.tasks))
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "using open task task-1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want the open task preferred", report.Warnings)
	}
	if due := h.todo.find("task-1").DueDate(); due != "2026-12-05" {
		t.Fatalf("open task due = %q, want 2026-12-05", due)
	}
	if due := h.todo.find("task-done").DueDate(); due != "2026-12-01" {
		t.Fatalf("completed duplicate was modified: due = %q", due)
	}
}

// raceTodo simulates the other instance winning the create between this run's
// task list and its create: it inserts a live task with the same origin and
// answers 409, as OpenTodo does for a key reused with different content.
type raceTodo struct {
	*fakeTodo
	scheduleID string
	fired      bool
}

func (r *raceTodo) CreateTask(ctx context.Context, input map[string]any, key string) (opentodo.Task, error) {
	if !r.fired && key == taskKey(r.scheduleID) {
		r.fired = true
		raw, err := json.Marshal(input)
		if err != nil {
			return opentodo.Task{}, err
		}
		var task opentodo.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			return opentodo.Task{}, err
		}
		// The other instance wrote a different origin URL, which is enough to
		// make the create content differ.
		task.ID = "task-other"
		if o := task.OriginValue(); o != nil {
			o.URL = "http://other-instance:5006"
			encoded, err := json.Marshal(o)
			if err != nil {
				return opentodo.Task{}, err
			}
			task.Origin = encoded
		}
		otherContent, err := json.Marshal(task)
		if err != nil {
			return opentodo.Task{}, err
		}
		r.fakeTodo.mu.Lock()
		r.fakeTodo.createCalls++
		r.fakeTodo.tasks = append(r.fakeTodo.tasks, task)
		r.fakeTodo.keyToID[key] = task.ID
		r.fakeTodo.keyToContent[key] = string(otherContent)
		r.fakeTodo.mu.Unlock()
		return opentodo.Task{}, apiConflict()
	}
	return r.fakeTodo.CreateTask(ctx, input, key)
}

func TestAdoptsTaskCreatedByConcurrentRun(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.sync.Todo = &raceTodo{fakeTodo: h.todo, scheduleID: "sched-a"}

	report := h.run(t)
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want the concurrent task adopted without a duplicate", len(h.todo.tasks))
	}
	if report.Created != 0 {
		t.Fatalf("created = %d, want 0 (the task already existed)", report.Created)
	}
	if h.todo.createCalls != 1 {
		t.Fatalf("create calls = %d, want 1 (the conflict is recovered by adoption)", h.todo.createCalls)
	}
	if len(report.Warnings) == 0 {
		t.Fatal("expected an adoption warning")
	}
}

func TestTwoInstancesConvergeToOneTask(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})

	optsA := h.sync.Opts
	optsA.ActualURL = "http://instance-a:5006"
	optsB := h.sync.Opts
	optsB.ActualURL = "http://instance-b:5006"

	reports := make([]Report, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		reports[0], errs[0] = (&Syncer{Actual: h.actual, Todo: h.todo, Opts: optsA}).Run(context.Background())
	}()
	go func() {
		defer wg.Done()
		reports[1], errs[1] = (&Syncer{Actual: h.actual, Todo: h.todo, Opts: optsB}).Run(context.Background())
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("instance %d: Run() error: %v", i, err)
		}
		if reports[i].Failed() {
			t.Fatalf("instance %d: errors: %v", i, reports[i].Errors)
		}
	}
	if len(h.todo.tasks) != 1 {
		t.Fatalf("tasks = %d, want exactly one after two concurrent runs", len(h.todo.tasks))
	}
}

func TestPushOnlyNeverTouchesTasks(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.sync.Opts.PushOnly = true

	report := h.run(t)
	if report.Created != 0 {
		t.Fatalf("created = %d, want 0", report.Created)
	}
	if h.todo.createCalls != 0 || h.todo.updateCalls != 0 || len(h.todo.tasks) != 0 {
		t.Fatalf("push-only run wrote tasks")
	}
}

func TestUnmanagedTaskWithLabelIsLeftAlone(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.todo.labels = []opentodo.Label{{ID: "label-1", Name: "payments"}}
	h.todo.tasks = []opentodo.Task{{
		ID:     "manual",
		Title:  "My own payment task",
		Due:    &opentodo.Due{Date: "2026-12-01"},
		Labels: []string{"label-1"},
	}}

	report := h.run(t)
	if report.Created != 1 {
		t.Fatalf("created = %d, want 1", report.Created)
	}
	manual := h.todo.find("manual")
	if manual.Title != "My own payment task" || manual.IsCompleted() {
		t.Fatalf("manual task was modified: %+v", manual)
	}
}

func TestScheduleMovedRealignsDue(t *testing.T) {
	active := dailySchedule("sched-a", "2026-12-01")
	h := newHarness(t, []actual.Schedule{active})
	h.run(t)

	h.actual.schedules[0].NextDate = "2026-12-05"
	report := h.run(t)
	if report.Updated == 0 {
		t.Fatalf("expected an update when the schedule moves")
	}
	if task := h.todo.find("task-1"); task.DueDate() != "2026-12-05" {
		t.Fatalf("due = %q, want 2026-12-05", task.DueDate())
	}
}
