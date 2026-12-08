package actual

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Client owns one long-lived helper process. Calls are serialized, so the
// helper's JSON-lines protocol needs no correlation beyond the request id.
type Client struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	decoder *json.Decoder
	stderr  *ringBuffer

	timeout time.Duration
	mu      sync.Mutex
	nextID  int
	closed  bool
	waited  bool
}

// HelperError is an error the helper reported for a request.
type HelperError struct {
	Code    string
	Message string
}

func (e *HelperError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("actual helper: %s (%s)", e.Message, e.Code)
	}
	return "actual helper: " + e.Message
}

// Start launches the Node helper and verifies it can open the budget.
func Start(ctx context.Context, nodePath, helperPath string, timeout time.Duration) (*Client, error) {
	if _, err := os.Stat(helperPath); err != nil {
		return nil, fmt.Errorf("actual helper not found at %s (set ACTUAL_HELPER_PATH): %w", helperPath, err)
	}

	c := &Client{
		stderr:  newRingBuffer(16 << 10),
		timeout: timeout,
	}

	cmd := exec.Command(nodePath, helperPath)
	cmd.Stderr = c.stderr
	cmd.Env = os.Environ()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("helper stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("helper stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start actual helper (%s): %w", nodePath, err)
	}

	c.cmd = cmd
	c.stdin = stdin
	c.decoder = json.NewDecoder(bufio.NewReaderSize(stdout, 1<<20))

	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := c.Ping(pingCtx); err != nil {
		c.kill()
		return nil, fmt.Errorf("actual helper failed to start: %w%s", err, c.stderrSuffix())
	}
	return c, nil
}

// Ping verifies the helper can reach Actual and open the configured budget.
func (c *Client) Ping(ctx context.Context) (PingInfo, error) {
	var info PingInfo
	err := c.call(ctx, "ping", nil, &info)
	return info, err
}

// Snapshot reads every schedule plus the transactions linked to schedules in
// the [from, to] window.
func (c *Client) Snapshot(ctx context.Context, from, to string) (Snapshot, error) {
	var snap Snapshot
	err := c.call(ctx, "snapshot", map[string]any{"from": from, "to": to}, &snap)
	return snap, err
}

// Post posts scheduled transactions and returns the schedules as they are
// after the helper synced.
func (c *Client) Post(ctx context.Context, items []PostItem) (PostResult, error) {
	var res PostResult
	err := c.call(ctx, "post", map[string]any{"items": items}, &res)
	return res, err
}

// Close asks the helper to shut down, then reaps the process.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	_, _ = fmt.Fprintln(c.stdin, `{"id":0,"cmd":"shutdown"}`)
	_ = c.stdin.Close()

	done := make(chan struct{})
	go func() {
		_ = c.cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		c.kill()
		<-done
	}
	c.waited = true
	return nil
}

func (c *Client) call(ctx context.Context, cmd string, payload map[string]any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return fmt.Errorf("actual helper is closed")
	}

	c.nextID++
	request := map[string]any{"id": c.nextID, "cmd": cmd}
	for k, v := range payload {
		request[k] = v
	}
	line, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode helper request: %w", err)
	}
	line = append(line, '\n')
	if _, err := c.stdin.Write(line); err != nil {
		return fmt.Errorf("write helper request: %w%s", err, c.stderrSuffix())
	}

	timeout := c.timeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		timeout = c.timeout
	}

	type response struct {
		ID    *int            `json:"id"`
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	ch := make(chan struct {
		resp response
		err  error
	}, 1)
	go func() {
		var r response
		err := c.decoder.Decode(&r)
		ch <- struct {
			resp response
			err  error
		}{r, err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		c.killLocked()
		return ctx.Err()
	case <-timer.C:
		c.killLocked()
		return fmt.Errorf("actual helper did not answer %q within %s%s", cmd, timeout, c.stderrSuffix())
	case got := <-ch:
		if got.err != nil {
			if got.err == io.EOF {
				return fmt.Errorf("actual helper exited unexpectedly%s", c.stderrSuffix())
			}
			return fmt.Errorf("read helper response: %w%s", got.err, c.stderrSuffix())
		}
		if got.resp.ID != nil && *got.resp.ID != c.nextID {
			return fmt.Errorf("helper response id mismatch: got %d, want %d", *got.resp.ID, c.nextID)
		}
		if !got.resp.OK {
			msg := "unknown helper error"
			code := ""
			if got.resp.Error != nil {
				msg = got.resp.Error.Message
				code = got.resp.Error.Code
			}
			return &HelperError{Code: code, Message: msg + c.stderrSuffix()}
		}
		if out != nil {
			if err := json.Unmarshal(got.resp.Data, out); err != nil {
				return fmt.Errorf("decode helper data for %q: %w", cmd, err)
			}
		}
		return nil
	}
}

// killLocked ends the process; the caller holds the mutex.
func (c *Client) killLocked() {
	c.closed = true
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

func (c *Client) kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killLocked()
}

func (c *Client) stderrSuffix() string {
	tail := strings.TrimSpace(c.stderr.String())
	if tail == "" {
		return ""
	}
	if len(tail) > 1500 {
		tail = "..." + tail[len(tail)-1500:]
	}
	return "\nhelper stderr:\n" + tail
}

// ringBuffer keeps the most recent writes for diagnostics.
type ringBuffer struct {
	mu   sync.Mutex
	max  int
	data []byte
}

func newRingBuffer(max int) *ringBuffer { return &ringBuffer{max: max} }

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = append(r.data, p...)
	if len(r.data) > r.max {
		r.data = r.data[len(r.data)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.data)
}
