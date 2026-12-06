// Package agent defines the protocol between the host and dupe-agent,
// the small HTTP server that runs as PID 1 inside every VM.
package agent

// Port is the vsock port the agent listens on inside the guest.
const Port = 52

type ExecRequest struct {
	Cmd       []string `json:"cmd"`
	Env       []string `json:"env,omitempty"`
	Dir       string   `json:"dir,omitempty"`
	Stdin     string   `json:"stdin,omitempty"`
	TimeoutMs int      `json:"timeout_ms,omitempty"`
}

type ExecResult struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// JobStatus is a command started in the background. Result is set once it
// has finished. A job that is running when the VM is snapshotted keeps
// running in every clone, under the same ID.
type JobStatus struct {
	ID      string      `json:"id"`
	Running bool        `json:"running"`
	Result  *ExecResult `json:"result,omitempty"`
}

// SyncRequest is sent right after a VM is restored from a snapshot. Every
// clone wakes up with the same clock and the same RNG state as the parent,
// so the host hands each one the current time and fresh entropy.
type SyncRequest struct {
	UnixNano int64  `json:"unix_nano"`
	Entropy  []byte `json:"entropy"`
}
