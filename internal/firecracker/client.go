// Package firecracker is a thin client for Firecracker's HTTP API, which it
// serves on a Unix socket. Only the calls dupevm needs are wrapped.
package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

type Client struct {
	http *http.Client
}

func NewClient(socketPath string) *Client {
	return &Client{http: &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}}
}

type MachineConfig struct {
	VcpuCount int `json:"vcpu_count"`
	MemMiB    int `json:"mem_size_mib"`
}

type BootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args,omitempty"`
}

type Drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

type Vsock struct {
	GuestCID int    `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

type NetworkInterface struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
	GuestMAC    string `json:"guest_mac,omitempty"`
}

type SnapshotCreate struct {
	SnapshotType string `json:"snapshot_type"`
	SnapshotPath string `json:"snapshot_path"`
	MemFilePath  string `json:"mem_file_path"`
}

type MemBackend struct {
	BackendType string `json:"backend_type"`
	BackendPath string `json:"backend_path"`
}

type SnapshotLoad struct {
	SnapshotPath string     `json:"snapshot_path"`
	MemBackend   MemBackend `json:"mem_backend"`
	ResumeVM     bool       `json:"resume_vm"`
	// Advance the guest's kvmclock by however long the snapshot sat on disk,
	// otherwise the guest thinks no time has passed.
	ClockRealtime bool `json:"clock_realtime,omitempty"`
}

func (c *Client) SetMachineConfig(ctx context.Context, m MachineConfig) error {
	return c.call(ctx, "PUT", "/machine-config", m)
}

func (c *Client) SetBootSource(ctx context.Context, b BootSource) error {
	return c.call(ctx, "PUT", "/boot-source", b)
}

func (c *Client) AddDrive(ctx context.Context, d Drive) error {
	return c.call(ctx, "PUT", "/drives/"+d.DriveID, d)
}

func (c *Client) SetVsock(ctx context.Context, v Vsock) error {
	return c.call(ctx, "PUT", "/vsock", v)
}

func (c *Client) AddNetworkInterface(ctx context.Context, n NetworkInterface) error {
	return c.call(ctx, "PUT", "/network-interfaces/"+n.IfaceID, n)
}

func (c *Client) Start(ctx context.Context) error {
	return c.call(ctx, "PUT", "/actions", map[string]string{"action_type": "InstanceStart"})
}

func (c *Client) Pause(ctx context.Context) error {
	return c.call(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"})
}

func (c *Client) Resume(ctx context.Context) error {
	return c.call(ctx, "PATCH", "/vm", map[string]string{"state": "Resumed"})
}

// CreateSnapshot writes a full snapshot. The VM must be paused.
func (c *Client) CreateSnapshot(ctx context.Context, statePath, memPath string) error {
	return c.call(ctx, "PUT", "/snapshot/create", SnapshotCreate{
		SnapshotType: "Full",
		SnapshotPath: statePath,
		MemFilePath:  memPath,
	})
}

// LoadSnapshot restores a snapshot into this (fresh, unconfigured) Firecracker.
// Guest memory is mmap'd from memPath privately, so clones of the same
// snapshot share every page they haven't written to.
func (c *Client) LoadSnapshot(ctx context.Context, statePath, memPath string, resume bool) error {
	return c.call(ctx, "PUT", "/snapshot/load", SnapshotLoad{
		SnapshotPath:  statePath,
		MemBackend:    MemBackend{BackendType: "File", BackendPath: memPath},
		ResumeVM:      resume,
		ClockRealtime: true,
	})
}

func (c *Client) call(ctx context.Context, method, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("firecracker %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			FaultMessage string `json:"fault_message"`
		}
		raw, _ := io.ReadAll(resp.Body)
		if json.Unmarshal(raw, &e) == nil && e.FaultMessage != "" {
			return fmt.Errorf("firecracker %s %s: %s", method, path, e.FaultMessage)
		}
		return fmt.Errorf("firecracker %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw)))
	}
	return nil
}
