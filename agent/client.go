package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to the agent inside one VM. Firecracker exposes the guest's
// vsock as a Unix socket: send "CONNECT <port>\n", get "OK ...\n", then it's
// a plain stream to the guest, and we run HTTP over it.
type Client struct {
	sockPath string
	http     *http.Client
}

func NewClient(vsockPath string) *Client {
	c := &Client{sockPath: vsockPath}
	c.http = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return Dial(ctx, vsockPath, Port)
			},
			// A snapshot resets every vsock connection, so pooled connections
			// would be dead after a restore. A fresh CONNECT costs ~100µs.
			DisableKeepAlives: true,
		},
	}
	return c
}

// Dial opens a stream to a guest vsock port through Firecracker's Unix socket.
func Dial(ctx context.Context, sockPath string, port uint32) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		conn.Close()
		return nil, err
	}
	// Read the reply one byte at a time so we don't swallow anything the
	// guest sends right after it.
	var line []byte
	buf := make([]byte, 1)
	for {
		if _, err := conn.Read(buf); err != nil {
			conn.Close()
			return nil, fmt.Errorf("vsock handshake: %w", err)
		}
		if buf[0] == '\n' {
			break
		}
		line = append(line, buf[0])
		if len(line) > 64 {
			conn.Close()
			return nil, errors.New("vsock handshake: reply too long")
		}
	}
	if !strings.HasPrefix(string(line), "OK ") {
		conn.Close()
		return nil, fmt.Errorf("vsock handshake: %q", line)
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func (c *Client) Health(ctx context.Context) error {
	return c.do(ctx, "GET", "/health", nil, nil)
}

// WaitReady polls the agent until it answers or ctx expires.
func (c *Client) WaitReady(ctx context.Context) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		err := c.Health(attempt)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("agent not ready: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// StartJob starts a command in the background and returns its ID.
func (c *Client) StartJob(ctx context.Context, req ExecRequest) (string, error) {
	var st JobStatus
	if err := c.do(ctx, "POST", "/jobs", req, &st); err != nil {
		return "", err
	}
	return st.ID, nil
}

// Job reports a job, waiting up to wait for it to finish first.
func (c *Client) Job(ctx context.Context, id string, wait time.Duration) (*JobStatus, error) {
	var st JobStatus
	path := fmt.Sprintf("/jobs/%s?wait_ms=%d", url.PathEscape(id), wait.Milliseconds())
	if err := c.do(ctx, "GET", path, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// KillJob kills a job's whole process tree and forgets it.
func (c *Client) KillJob(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/jobs/"+url.PathEscape(id), nil, nil)
}

func (c *Client) Sync(ctx context.Context, req SyncRequest) error {
	return c.do(ctx, "POST", "/sync", req, nil)
}

func (c *Client) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://agent/files?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp.Body, nil
}

func (c *Client) WriteFile(ctx context.Context, path string, mode uint32, r io.Reader) error {
	u := fmt.Sprintf("http://agent/files?path=%s&mode=%o", url.QueryEscape(path), mode)
	req, err := http.NewRequestWithContext(ctx, "PUT", u, r)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// ErrNotFound is returned when the agent reports a missing file.
var ErrNotFound = errors.New("not found")

func readError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(string(msg)))
	}
	return fmt.Errorf("agent: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
}
