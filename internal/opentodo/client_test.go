package opentodo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func testServer(t *testing.T) (*Client, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok", "version": "1.17.2", "app_sign_in": true})
	})
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("missing bearer token on /me: %q", r.Header.Get("Authorization"))
		}
		writeJSON(w, 200, map[string]any{
			"user": map[string]any{"id": "u1", "email": "me@example.com"},
			"auth": map[string]any{"method": "token", "scope": "full"},
		})
	})
	mux.HandleFunc("/api/v1/labels", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, map[string]any{"labels": []map[string]any{
				{"id": "l1", "name": "payments"},
				{"id": "l2", "name": "home"},
			}})
		case http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != "new-label" {
				t.Errorf("label name = %v", body["name"])
			}
			writeJSON(w, 201, map[string]any{"id": "l3", "name": "new-label"})
		}
	})
	mux.HandleFunc("/api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]any{"tasks": []map[string]any{
				{"id": "t1", "title": "Rent", "due": map[string]any{"date": "2026-12-01"}},
			}})
			return
		}
		if r.Header.Get("Idempotency-Key") != "key-1" {
			t.Errorf("idempotency key = %q", r.Header.Get("Idempotency-Key"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["title"] != "Rent" {
			t.Errorf("title = %v", body["title"])
		}
		writeJSON(w, 201, map[string]any{"id": "t2", "title": "Rent"})
	})
	mux.HandleFunc("/api/v1/tasks/t1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("method = %s", r.Method)
		}
		writeJSON(w, 200, map[string]any{"id": "t1", "title": "Rent", "completed_at": 123})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", "secret"), srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestHealthAndMe(t *testing.T) {
	c, _ := testServer(t)
	ctx := context.Background()

	h, err := c.Health(ctx)
	if err != nil || h.Version != "1.17.2" {
		t.Fatalf("Health = %+v, %v", h, err)
	}
	me, err := c.Me(ctx)
	if err != nil || me.Auth.Scope != "full" || me.User.Email != "me@example.com" {
		t.Fatalf("Me = %+v, %v", me, err)
	}
}

func TestListTasksAndLabels(t *testing.T) {
	c, _ := testServer(t)
	ctx := context.Background()

	tasks, err := c.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].ID != "t1" || tasks[0].DueDate() != "2026-12-01" {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
	labels, err := c.ListLabels(ctx)
	if err != nil || len(labels) != 2 {
		t.Fatalf("labels = %+v, %v", labels, err)
	}
}

func TestEnsureLabel(t *testing.T) {
	c, _ := testServer(t)
	ctx := context.Background()

	existing, created, err := c.EnsureLabel(ctx, "payments")
	if err != nil || created || existing.ID != "l1" {
		t.Fatalf("existing label = %+v created=%v err=%v", existing, created, err)
	}
	fresh, created, err := c.EnsureLabel(ctx, "new-label")
	if err != nil || !created || fresh.ID != "l3" {
		t.Fatalf("new label = %+v created=%v err=%v", fresh, created, err)
	}
}

func TestCreateAndUpdateTask(t *testing.T) {
	c, _ := testServer(t)
	ctx := context.Background()

	task, err := c.CreateTask(ctx, map[string]any{"title": "Rent"}, "key-1")
	if err != nil || task.ID != "t2" {
		t.Fatalf("CreateTask = %+v, %v", task, err)
	}
	updated, err := c.UpdateTask(ctx, "t1", map[string]any{"completed_at": 123})
	if err != nil || updated.CompletedAt == nil || *updated.CompletedAt != 123 {
		t.Fatalf("UpdateTask = %+v, %v", updated, err)
	}
}

func TestAPIErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"code":"invalid_input","message":"task.priority must be an integer"}}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "secret")
	_, err := c.ListTasks(context.Background())
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if apiErr.Status != 400 || apiErr.Code != "invalid_input" || !strings.Contains(apiErr.Message, "priority") {
		t.Fatalf("APIError = %+v", apiErr)
	}
}

func TestListTasksIncludingDeleted(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("include_deleted")
		writeJSON(w, 200, map[string]any{"tasks": []map[string]any{{"id": "t1", "deleted_at": 1}}})
	}))
	defer srv.Close()

	c := New(srv.URL, "secret")
	tasks, err := c.ListTasksIncludingDeleted(context.Background())
	if err != nil {
		t.Fatalf("ListTasksIncludingDeleted: %v", err)
	}
	if query != "true" {
		t.Fatalf("include_deleted = %q, want true", query)
	}
	if len(tasks) != 1 || !tasks[0].IsDeleted() {
		t.Fatalf("tasks = %+v", tasks)
	}
}

func TestRetriesServerErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		writeJSON(w, 200, map[string]any{"tasks": []map[string]any{}})
	}))
	defer srv.Close()

	c := New(srv.URL, "secret")
	tasks, err := c.ListTasks(context.Background())
	if err != nil {
		t.Fatalf("ListTasks after retry: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("tasks = %v", tasks)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}
