// Package client is a Go client for the dupevm daemon.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
)

const DefaultURL = "http://127.0.0.1:7070"

type Client struct {
	base string
	http *http.Client
}

func New(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultURL
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{}}
}

// APIError is a non-2xx answer from the daemon.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (c *Client) Info(ctx context.Context) (*api.Info, error) {
	var out api.Info
	return &out, c.do(ctx, "GET", "/v1/info", nil, &out)
}

func (c *Client) CreateVM(ctx context.Context, req api.CreateVMRequest) (*api.VM, error) {
	var out api.VM
	return &out, c.do(ctx, "POST", "/v1/vms", req, &out)
}

func (c *Client) ListVMs(ctx context.Context) ([]api.VM, error) {
	var out []api.VM
	return out, c.do(ctx, "GET", "/v1/vms", nil, &out)
}

func (c *Client) GetVM(ctx context.Context, id string) (*api.VM, error) {
	var out api.VM
	return &out, c.do(ctx, "GET", "/v1/vms/"+url.PathEscape(id), nil, &out)
}

func (c *Client) DestroyVM(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/v1/vms/"+url.PathEscape(id), nil, nil)
}

func (c *Client) Exec(ctx context.Context, id string, req agent.ExecRequest) (*agent.ExecResult, error) {
	var out agent.ExecResult
	return &out, c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/exec", req, &out)
}

// StartJob starts a command in the background and returns its ID.
func (c *Client) StartJob(ctx context.Context, id string, req agent.ExecRequest) (string, error) {
	var out agent.JobStatus
	err := c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/jobs", req, &out)
	return out.ID, err
}

// Job reports a job, waiting up to wait for it to finish.
func (c *Client) Job(ctx context.Context, id, jobID string, wait time.Duration) (*agent.JobStatus, error) {
	var out agent.JobStatus
	path := fmt.Sprintf("/v1/vms/%s/jobs/%s?wait=%s", url.PathEscape(id), url.PathEscape(jobID), wait)
	return &out, c.do(ctx, "GET", path, nil, &out)
}

// WaitJob blocks until a job finishes.
func (c *Client) WaitJob(ctx context.Context, id, jobID string) (*agent.ExecResult, error) {
	for {
		st, err := c.Job(ctx, id, jobID, time.Minute)
		if err != nil {
			return nil, err
		}
		if !st.Running {
			return st.Result, nil
		}
	}
}

func (c *Client) KillJob(ctx context.Context, id, jobID string) error {
	return c.do(ctx, "DELETE", "/v1/vms/"+url.PathEscape(id)+"/jobs/"+url.PathEscape(jobID), nil, nil)
}

func (c *Client) Pause(ctx context.Context, id string) (*api.VM, error) {
	var out api.VM
	return &out, c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/pause", nil, &out)
}

func (c *Client) Resume(ctx context.Context, id string) (*api.VM, error) {
	var out api.VM
	return &out, c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/resume", nil, &out)
}

func (c *Client) Snapshot(ctx context.Context, id string) (*api.Snapshot, error) {
	var out api.Snapshot
	return &out, c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/snapshot", nil, &out)
}

func (c *Client) Fork(ctx context.Context, id string, count int, keep bool) (*api.ForkResponse, error) {
	var out api.ForkResponse
	return &out, c.do(ctx, "POST", "/v1/vms/"+url.PathEscape(id)+"/fork", api.ForkRequest{Count: count, Keep: keep}, &out)
}

func (c *Client) ListSnapshots(ctx context.Context) ([]api.Snapshot, error) {
	var out []api.Snapshot
	return out, c.do(ctx, "GET", "/v1/snapshots", nil, &out)
}

func (c *Client) DeleteSnapshot(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/v1/snapshots/"+url.PathEscape(id), nil, nil)
}

func (c *Client) Restore(ctx context.Context, snapID string, count int) ([]api.VM, error) {
	var out []api.VM
	return out, c.do(ctx, "POST", "/v1/snapshots/"+url.PathEscape(snapID)+"/restore", api.RestoreRequest{Count: count}, &out)
}

func (c *Client) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/v1/vms/"+url.PathEscape(id)+"/files?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	return io.ReadAll(resp.Body)
}

func (c *Client) WriteFile(ctx context.Context, id, path string, mode uint32, data io.Reader) error {
	u := fmt.Sprintf("%s/v1/vms/%s/files?path=%s&mode=%o", c.base, url.PathEscape(id), url.QueryEscape(path), mode)
	req, err := http.NewRequestWithContext(ctx, "PUT", u, data)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp)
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
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil || method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json") // the daemon requires it on POST
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func decodeError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e api.Error
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return &APIError{Status: resp.StatusCode, Message: e.Error}
	}
	return &APIError{Status: resp.StatusCode, Message: fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))}
}
