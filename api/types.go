// Package api holds the types the dupevm daemon speaks over HTTP.
package api

import "time"

type VMState string

// VM states: creating -> running <-> paused, and any of them -> destroying.
// creating and destroying are saved before the work starts, so after a crash
// the reconciler knows what to finish.
const (
	StateCreating   VMState = "creating"
	StateRunning    VMState = "running"
	StatePaused     VMState = "paused"
	StateDestroying VMState = "destroying"
)

type VM struct {
	ID         string    `json:"id"`
	State      VMState   `json:"state"`
	Vcpus      int       `json:"vcpus"`
	MemMiB     int       `json:"mem_mib"`
	Network    bool      `json:"network"`
	IP         string    `json:"ip,omitempty"`
	SnapshotID string    `json:"snapshot_id,omitempty"` // set if restored from a snapshot
	CreatedAt  time.Time `json:"created_at"`
	ReadyMs    float64   `json:"ready_ms"` // time from request to agent answering
	Pid        int       `json:"pid"`
	Slot       int       `json:"-"`
}

type SnapshotState string

const (
	SnapshotCreating SnapshotState = "creating"
	SnapshotReady    SnapshotState = "ready"
)

type Snapshot struct {
	ID        string        `json:"id"`
	State     SnapshotState `json:"state"`
	VMID      string        `json:"vm_id"`
	Vcpus     int           `json:"vcpus"`
	MemMiB    int           `json:"mem_mib"`
	Network   bool          `json:"network"`
	CreatedAt time.Time     `json:"created_at"`
	TookMs    float64       `json:"took_ms"`
	MemBytes  int64         `json:"mem_bytes"`
	DiskBytes int64         `json:"disk_bytes"` // allocated, not apparent
}

type CreateVMRequest struct {
	Vcpus   int  `json:"vcpus,omitempty"`
	MemMiB  int  `json:"mem_mib,omitempty"`
	Network bool `json:"network,omitempty"`
}

type ForkRequest struct {
	Count int `json:"count"`
	// Keep the snapshot the fork makes. By default it's deleted once the
	// clones are running, since they no longer need it.
	Keep bool `json:"keep,omitempty"`
}

type ForkResponse struct {
	Snapshot Snapshot `json:"snapshot"`
	VMs      []VM     `json:"vms"`
	TookMs   float64  `json:"took_ms"`
}

type RestoreRequest struct {
	Count int `json:"count"`
}

type Error struct {
	Error string `json:"error"`
}

type Info struct {
	Version     string `json:"version"`
	DataDir     string `json:"data_dir"`
	Reflink     bool   `json:"reflink"`
	Network     bool   `json:"network"` // daemon can give VMs a network
	VMs         int    `json:"vms"`
	Snapshots   int    `json:"snapshots"`
	Firecracker string `json:"firecracker"`
	Kernel      string `json:"kernel"`
	Rootfs      string `json:"rootfs"`
}
