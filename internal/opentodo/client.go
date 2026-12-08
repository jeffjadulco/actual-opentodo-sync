// Package opentodo is a small client for OpenTodo's REST API (/api/v1).
package opentodo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one OpenTodo server with a bearer token.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// New builds a client. baseURL may end with a slash.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 60 * time.Second},
	}
}

// APIError is a structured error returned by OpenTodo.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("opentodo: HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("opentodo: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// Retryable reports whether repeating the request could help.
func (e *APIError) Retryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any, headers map[string]string) error {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
	}

	endpoint := c.baseURL + path
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			delay := time.Duration(300*(1<<uint(attempt-1))) * time.Millisecond
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}

		req, reqErr := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
		if reqErr != nil {
			return fmt.Errorf("build request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "actual-opentodo-sync/1.0")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, doErr := c.http.Do(req)
		if doErr != nil {
			lastErr = fmt.Errorf("%s %s: %w", method, path, doErr)
			continue
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("%s %s: read body: %w", method, path, readErr)
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(bytes.TrimSpace(data)) > 0 {
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("%s %s: decode response: %w", method, path, err)
				}
			}
			return nil
		}

		apiErr := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
		var env errorEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error.Message != "" {
			apiErr.Code = env.Error.Code
			apiErr.Message = env.Error.Message
		}
		if apiErr.Retryable() {
			lastErr = apiErr
			if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
				if secs, err := strconv.Atoi(retryAfter); err == nil && secs > 0 && secs <= 30 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Duration(secs) * time.Second):
					}
				}
			}
			continue
		}
		return apiErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%s %s: request failed", method, path)
	}
	return lastErr
}

// Health checks that the server answers without authentication.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	err := c.do(ctx, http.MethodGet, "/api/v1/health", nil, &h, nil)
	return h, err
}

// Me returns the account and credential behind the token.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var m Me
	err := c.do(ctx, http.MethodGet, "/api/v1/me", nil, &m, nil)
	return m, err
}

// ListTasks returns all tasks visible to the token, completed ones included.
func (c *Client) ListTasks(ctx context.Context) ([]Task, error) {
	return c.listTasks(ctx, false)
}

// ListTasksIncludingDeleted also returns tasks in the Trash. A keyed create can
// conflict with a task the plain list does not show, so recovery needs this.
func (c *Client) ListTasksIncludingDeleted(ctx context.Context) ([]Task, error) {
	return c.listTasks(ctx, true)
}

func (c *Client) listTasks(ctx context.Context, includeDeleted bool) ([]Task, error) {
	var resp struct {
		Tasks []Task `json:"tasks"`
	}
	path := "/api/v1/tasks"
	if includeDeleted {
		path += "?include_deleted=true"
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &resp, nil); err != nil {
		return nil, err
	}
	return resp.Tasks, nil
}

// ListLabels returns every label visible to the token.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	var resp struct {
		Labels []Label `json:"labels"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/labels", nil, &resp, nil); err != nil {
		return nil, err
	}
	return resp.Labels, nil
}

// EnsureLabel returns the id of name, creating the label when it is missing.
// Existing labels are matched case-insensitively; the created flag tells the
// caller whether a POST happened.
func (c *Client) EnsureLabel(ctx context.Context, name string) (label Label, created bool, err error) {
	labels, err := c.ListLabels(ctx)
	if err != nil {
		return Label{}, false, err
	}
	for _, l := range labels {
		if strings.EqualFold(l.Name, name) && l.DeletedAt == nil {
			return l, false, nil
		}
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/labels", map[string]any{"name": name}, &label, nil); err != nil {
		// Two runs racing can both miss the label and both post it. OpenTodo
		// answers 200 with the existing label on a repeat, so a conflict here is
		// unusual, but re-reading is harmless and idempotent.
		if apiErr, ok := err.(*APIError); ok && apiErr.Status == http.StatusConflict {
			labels, listErr := c.ListLabels(ctx)
			if listErr == nil {
				for _, l := range labels {
					if strings.EqualFold(l.Name, name) && l.DeletedAt == nil {
						return l, false, nil
					}
				}
			}
		}
		return Label{}, false, err
	}
	return label, true, nil
}

// CreateTask creates a task. idempotencyKey may be empty; when set, a retry
// with the same key returns the already created task instead of a duplicate.
func (c *Client) CreateTask(ctx context.Context, input map[string]any, idempotencyKey string) (Task, error) {
	headers := map[string]string{}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}
	var task Task
	err := c.do(ctx, http.MethodPost, "/api/v1/tasks", input, &task, headers)
	return task, err
}

// UpdateTask applies a partial update and returns the updated task.
func (c *Client) UpdateTask(ctx context.Context, id string, fields map[string]any) (Task, error) {
	var task Task
	err := c.do(ctx, http.MethodPatch, "/api/v1/tasks/"+url.PathEscape(id), fields, &task, nil)
	return task, err
}
