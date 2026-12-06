// Package daemon manages VMs and snapshots and serves the HTTP API.
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/internal/firecracker"
	"github.com/x-maues/dupevm/internal/fsutil"
	"github.com/x-maues/dupevm/internal/network"
	"github.com/x-maues/dupevm/internal/store"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid request")
)

type Config struct {
	DataDir     string
	Firecracker string
	Kernel      string
	Rootfs      string
	Vcpus       int
	MemMiB      int
	BootTimeout time.Duration
	// MaxVMs caps how many VMs can exist at once, so a runaway fork can't
	// eat all the host's memory.
	MaxVMs int
}

const bootArgs = "console=ttyS0 reboot=k panic=1 pci=off quiet " +
	// skip probing a PS/2 keyboard that isn't there, saves ~400ms of boot
	"i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd " +
	"init=/usr/local/bin/dupe-agent"

type Manager struct {
	cfg     Config
	store   *store.Store
	log     *slog.Logger
	reflink bool
	netErr  error // why networking is unavailable, nil if it works

	mu  sync.Mutex // guards vms and slot allocation
	vms map[string]*instance
}

// instance is a live VM. Its mu serializes lifecycle operations (pause,
// snapshot, destroy) on that one VM; exec and file calls don't take it.
//
// calls is held shared by every request to the agent and exclusively by a
// snapshot. A snapshot resets the guest's vsock connections, and a request
// that is open at that moment never gets an answer, so the snapshot waits for
// open requests to finish. Exec polls in short requests to keep that wait short.
type instance struct {
	mu    sync.Mutex
	calls sync.RWMutex
	vm    api.VM
	dir   string
	proc  *firecracker.Process
	fc    *firecracker.Client
	agent *agent.Client
	gone  bool // destroyed and removed from Manager.vms
}

func New(cfg Config, log *slog.Logger) (*Manager, error) {
	for _, d := range []string{cfg.DataDir, vmsDir(cfg), snapsDir(cfg)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	// Unix socket paths are capped at 108 bytes, and every VM has two.
	if n := len(filepath.Join(vmsDir(cfg), "vm-xxxxxxxx", firecracker.VsockSocket)); n > 100 {
		return nil, fmt.Errorf("data dir %q is too deep: socket paths would be %d bytes", cfg.DataDir, n)
	}
	for _, f := range []string{cfg.Firecracker, cfg.Kernel, cfg.Rootfs} {
		if _, err := os.Stat(f); err != nil {
			return nil, err
		}
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "dupevm.db"))
	if err != nil {
		return nil, err
	}
	m := &Manager{
		cfg:     cfg,
		store:   st,
		log:     log,
		vms:     map[string]*instance{},
		reflink: fsutil.SupportsReflink(cfg.DataDir),
		netErr:  network.Available(),
	}
	if !m.reflink {
		log.Warn("data dir can't reflink, every VM disk will be a full copy; see scripts/setup-storage.sh", "dir", cfg.DataDir)
	}
	if m.netErr == nil {
		if err := network.SetupHost(); err != nil {
			m.netErr = err
		}
	}
	if m.netErr != nil {
		log.Info("networking disabled", "reason", m.netErr)
	}
	if err := m.reconcile(); err != nil {
		st.Close()
		return nil, fmt.Errorf("reconcile: %w", err)
	}
	return m, nil
}

func (m *Manager) Close() error { return m.store.Close() }

func (m *Manager) Info() api.Info {
	m.mu.Lock()
	n := len(m.vms)
	m.mu.Unlock()
	snaps, _ := m.store.ListSnapshots()
	return api.Info{
		DataDir:     m.cfg.DataDir,
		Reflink:     m.reflink,
		Network:     m.netErr == nil,
		VMs:         n,
		Snapshots:   len(snaps),
		Firecracker: m.cfg.Firecracker,
		Kernel:      m.cfg.Kernel,
		Rootfs:      m.cfg.Rootfs,
	}
}

// Create boots a fresh VM from the base kernel and rootfs.
func (m *Manager) Create(ctx context.Context, req api.CreateVMRequest) (*api.VM, error) {
	start := time.Now()
	if req.Vcpus == 0 {
		req.Vcpus = m.cfg.Vcpus
	}
	if req.MemMiB == 0 {
		req.MemMiB = m.cfg.MemMiB
	}
	if req.Vcpus < 1 || req.Vcpus > 32 || req.MemMiB < 64 {
		return nil, fmt.Errorf("%w: need 1-32 vcpus and at least 64 MiB", ErrInvalid)
	}
	inst, err := m.reserve(req.Vcpus, req.MemMiB, req.Network, "")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			m.discard(inst)
		}
	}()

	if _, err := fsutil.CloneFile(m.cfg.Rootfs, filepath.Join(inst.dir, "rootfs.ext4")); err != nil {
		return nil, err
	}
	if err := m.launch(ctx, inst); err != nil {
		return nil, err
	}

	args := bootArgs
	if inst.vm.Network {
		args += " " + network.KernelArgs()
	}
	fc := inst.fc
	steps := []func(context.Context) error{
		func(ctx context.Context) error {
			return fc.SetMachineConfig(ctx, firecracker.MachineConfig{VcpuCount: req.Vcpus, MemMiB: req.MemMiB})
		},
		func(ctx context.Context) error {
			return fc.SetBootSource(ctx, firecracker.BootSource{KernelImagePath: m.cfg.Kernel, BootArgs: args})
		},
		func(ctx context.Context) error {
			return fc.AddDrive(ctx, firecracker.Drive{DriveID: "rootfs", PathOnHost: "rootfs.ext4", IsRootDevice: true})
		},
		func(ctx context.Context) error {
			return fc.SetVsock(ctx, firecracker.Vsock{GuestCID: 3, UDSPath: firecracker.VsockSocket})
		},
	}
	if inst.vm.Network {
		steps = append(steps, func(ctx context.Context) error {
			return fc.AddNetworkInterface(ctx, firecracker.NetworkInterface{
				IfaceID: "eth0", HostDevName: network.TapDevice, GuestMAC: network.GuestMAC,
			})
		})
	}
	steps = append(steps, fc.Start)
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}

	bootCtx, cancel := context.WithTimeout(ctx, m.cfg.BootTimeout)
	defer cancel()
	if err := inst.agent.WaitReady(bootCtx); err != nil {
		return nil, fmt.Errorf("%w; console: %s", err, consoleTail(inst.dir))
	}

	if err := m.markRunning(inst, start); err != nil {
		return nil, err
	}
	ok = true
	m.log.Info("vm created", "id", inst.vm.ID, "ready_ms", inst.vm.ReadyMs)
	return m.Get(inst.vm.ID)
}

// Snapshot pauses the VM, saves its memory, CPU state and disk, and resumes it.
func (m *Manager) Snapshot(ctx context.Context, id string) (*api.Snapshot, error) {
	inst, err := m.instance(id)
	if err != nil {
		return nil, err
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.vm.State != api.StateRunning {
		return nil, fmt.Errorf("%w: vm %s is %s", ErrConflict, id, inst.vm.State)
	}

	start := time.Now()
	snap := &api.Snapshot{
		ID:        newID("snap"),
		State:     api.SnapshotCreating,
		VMID:      id,
		Vcpus:     inst.vm.Vcpus,
		MemMiB:    inst.vm.MemMiB,
		Network:   inst.vm.Network,
		CreatedAt: start,
	}
	dir := m.snapDir(snap.ID)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	if err := m.store.InsertSnapshot(snap); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	fail := func(err error) (*api.Snapshot, error) {
		os.RemoveAll(dir)
		m.store.DeleteSnapshot(snap.ID)
		return nil, err
	}

	inst.calls.Lock()
	defer inst.calls.Unlock()
	if err := inst.fc.Pause(ctx); err != nil {
		return fail(err)
	}
	err = inst.fc.CreateSnapshot(ctx, filepath.Join(dir, "state"), filepath.Join(dir, "mem"))
	if err == nil {
		// Copy the disk while the guest is still frozen, so it matches the
		// memory image exactly.
		_, err = fsutil.CloneFile(filepath.Join(inst.dir, "rootfs.ext4"), filepath.Join(dir, "rootfs.ext4"))
	}
	if rerr := inst.fc.Resume(context.WithoutCancel(ctx)); rerr != nil && err == nil {
		err = fmt.Errorf("resume after snapshot: %w", rerr)
	}
	if err != nil {
		return fail(err)
	}

	snap.State = api.SnapshotReady
	snap.TookMs = msSince(start)
	snap.MemBytes = fsutil.DiskUsage(filepath.Join(dir, "mem"))
	snap.DiskBytes = fsutil.DiskUsage(filepath.Join(dir, "rootfs.ext4"))
	if err := m.store.UpdateSnapshot(snap); err != nil {
		return fail(err)
	}
	m.log.Info("snapshot created", "id", snap.ID, "vm", id, "took_ms", snap.TookMs)
	return snap, nil
}

// Restore starts count VMs from a snapshot in parallel. If any of them fails,
// the others are destroyed too.
func (m *Manager) Restore(ctx context.Context, snapID string, count int) ([]api.VM, error) {
	if count < 1 {
		return nil, fmt.Errorf("%w: count must be at least 1", ErrInvalid)
	}
	snap, err := m.store.GetSnapshot(snapID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && snap.State != api.SnapshotReady) {
		return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, snapID)
	}
	if err != nil {
		return nil, err
	}

	vms := make([]api.VM, count)
	errs := make([]error, count)
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			vm, err := m.restoreOne(ctx, snap)
			if err != nil {
				errs[i] = err
				return
			}
			vms[i] = *vm
		}()
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		for _, vm := range vms {
			if vm.ID != "" {
				m.Destroy(context.WithoutCancel(ctx), vm.ID)
			}
		}
		return nil, err
	}
	return vms, nil
}

func (m *Manager) restoreOne(ctx context.Context, snap *api.Snapshot) (*api.VM, error) {
	start := time.Now()
	inst, err := m.reserve(snap.Vcpus, snap.MemMiB, snap.Network, snap.ID)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			m.discard(inst)
		}
	}()

	sdir := m.snapDir(snap.ID)
	if _, err := fsutil.CloneFile(filepath.Join(sdir, "rootfs.ext4"), filepath.Join(inst.dir, "rootfs.ext4")); err != nil {
		return nil, err
	}
	if err := m.launch(ctx, inst); err != nil {
		return nil, err
	}
	if err := inst.fc.LoadSnapshot(ctx, filepath.Join(sdir, "state"), filepath.Join(sdir, "mem"), true); err != nil {
		return nil, fmt.Errorf("%w; console: %s", err, consoleTail(inst.dir))
	}

	// Clones start with the parent's clock and RNG state. Fix both before
	// anything else talks to the clone.
	entropy := make([]byte, 64)
	rand.Read(entropy)
	syncCtx, cancel := context.WithTimeout(ctx, m.cfg.BootTimeout)
	defer cancel()
	if err := inst.agent.WaitReady(syncCtx); err != nil {
		return nil, err
	}
	if err := inst.agent.Sync(syncCtx, agent.SyncRequest{UnixNano: time.Now().UnixNano(), Entropy: entropy}); err != nil {
		return nil, fmt.Errorf("sync clone: %w", err)
	}

	if err := m.markRunning(inst, start); err != nil {
		return nil, err
	}
	ok = true
	return m.Get(inst.vm.ID)
}

// Fork snapshots a running VM and restores count copies of it. The parent
// keeps running. The snapshot is deleted afterwards unless keep is set.
func (m *Manager) Fork(ctx context.Context, id string, count int, keep bool) (*api.ForkResponse, error) {
	if count < 1 {
		return nil, fmt.Errorf("%w: count must be at least 1", ErrInvalid)
	}
	start := time.Now()
	snap, err := m.Snapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	vms, err := m.Restore(ctx, snap.ID, count)
	if !keep || err != nil {
		// Clones have mapped the memory file and copied the disk, so the
		// snapshot can go even while they run.
		if derr := m.DeleteSnapshot(snap.ID); derr != nil {
			m.log.Error("delete fork snapshot", "id", snap.ID, "err", derr)
		}
	}
	if err != nil {
		return nil, err
	}
	m.log.Info("forked", "vm", id, "count", count, "took_ms", msSince(start))
	return &api.ForkResponse{Snapshot: *snap, VMs: vms, TookMs: msSince(start)}, nil
}

func (m *Manager) Pause(ctx context.Context, id string) (*api.VM, error) {
	return m.setPaused(ctx, id, true)
}

func (m *Manager) Resume(ctx context.Context, id string) (*api.VM, error) {
	return m.setPaused(ctx, id, false)
}

func (m *Manager) setPaused(ctx context.Context, id string, pause bool) (*api.VM, error) {
	inst, err := m.instance(id)
	if err != nil {
		return nil, err
	}
	inst.mu.Lock()
	from, to, call := api.StateRunning, api.StatePaused, inst.fc.Pause
	if !pause {
		from, to, call = api.StatePaused, api.StateRunning, inst.fc.Resume
	}
	if inst.vm.State != from {
		state := inst.vm.State
		inst.mu.Unlock()
		return nil, fmt.Errorf("%w: vm %s is %s", ErrConflict, id, state)
	}
	err = call(ctx)
	if err == nil {
		inst.vm.State = to
		err = m.store.SetVMState(id, to)
	}
	inst.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return m.Get(id)
}

// Destroy kills the VM and removes everything it owned. It records
// "destroying" first, so a crash halfway gets finished on restart. If cleanup
// fails the VM stays in "destroying", and calling Destroy again retries it.
func (m *Manager) Destroy(ctx context.Context, id string) error {
	inst, err := m.instance(id)
	if err != nil {
		return err
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.gone {
		// another Destroy finished while we waited for the lock
		return fmt.Errorf("%w: vm %s", ErrNotFound, id)
	}
	if inst.vm.State != api.StateDestroying {
		inst.vm.State = api.StateDestroying
		if err := m.store.SetVMState(id, api.StateDestroying); err != nil {
			return err
		}
	}
	if err := m.cleanup(inst.vm.ID, inst.vm.Slot, inst.proc); err != nil {
		return fmt.Errorf("destroy %s (retry to finish): %w", id, err)
	}
	inst.gone = true
	m.mu.Lock()
	delete(m.vms, id)
	m.mu.Unlock()
	m.log.Info("vm destroyed", "id", id)
	return nil
}

func (m *Manager) DeleteSnapshot(id string) error {
	if _, err := m.store.GetSnapshot(id); err != nil {
		return fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
	}
	// Running clones keep working: they hold their own disk copy, and the
	// memory file stays alive for as long as something has it mapped.
	if err := m.removeUnder(snapsDir(m.cfg), m.snapDir(id)); err != nil {
		return err
	}
	return m.store.DeleteSnapshot(id)
}

// Exec runs a command and waits for it. It runs as a job underneath, so it
// survives the VM being snapshotted halfway. If ctx ends first, the command
// is killed.
func (m *Manager) Exec(ctx context.Context, id string, req agent.ExecRequest) (*agent.ExecResult, error) {
	started, err := m.StartJob(ctx, id, req)
	if err != nil {
		return nil, err
	}
	for {
		st, err := m.Job(ctx, id, started.ID, time.Hour)
		if err != nil {
			if ctx.Err() != nil {
				m.KillJob(context.WithoutCancel(ctx), id, started.ID)
			}
			return nil, err
		}
		if !st.Running {
			// done: forget it so the agent doesn't keep the output around
			m.KillJob(ctx, id, started.ID)
			return st.Result, nil
		}
	}
}

// StartJob starts a command in the background.
func (m *Manager) StartJob(ctx context.Context, id string, req agent.ExecRequest) (*agent.JobStatus, error) {
	if len(req.Cmd) == 0 {
		return nil, fmt.Errorf("%w: cmd is empty", ErrInvalid)
	}
	var jobID string
	err := m.agentCall(id, func(a *agent.Client) (err error) {
		jobID, err = a.StartJob(ctx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &agent.JobStatus{ID: jobID, Running: true}, nil
}

// Job reports a job, waiting up to wait for it to finish. It polls the agent
// in short steps so a snapshot is never kept waiting long.
func (m *Manager) Job(ctx context.Context, id, jobID string, wait time.Duration) (*agent.JobStatus, error) {
	deadline := time.Now().Add(wait)
	for {
		if m.isPaused(id) {
			// the guest can't answer while paused; wait for a resume
			if time.Until(deadline) <= 0 {
				return &agent.JobStatus{ID: jobID, Running: true}, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		step := min(time.Until(deadline), time.Second)
		var st *agent.JobStatus
		err := m.agentCall(id, func(a *agent.Client) error {
			// the agent answers within step; the extra time covers a paused VM
			callCtx, cancel := context.WithTimeout(ctx, step+30*time.Second)
			defer cancel()
			var err error
			st, err = a.Job(callCtx, jobID, max(step, 0))
			return err
		})
		if errors.Is(err, agent.ErrNotFound) {
			return nil, fmt.Errorf("%w: job %s", ErrNotFound, jobID)
		}
		if err != nil || !st.Running || time.Until(deadline) <= 0 {
			return st, err
		}
	}
}

// KillJob kills a job's whole process tree, or forgets a finished one.
func (m *Manager) KillJob(ctx context.Context, id, jobID string) error {
	err := m.agentCall(id, func(a *agent.Client) error { return a.KillJob(ctx, jobID) })
	if errors.Is(err, agent.ErrNotFound) {
		return fmt.Errorf("%w: job %s", ErrNotFound, jobID)
	}
	return err
}

func (m *Manager) ReadFile(ctx context.Context, id, path string) (io.ReadCloser, error) {
	inst, err := m.runningInstance(id)
	if err != nil {
		return nil, err
	}
	inst.calls.RLock()
	rc, err := inst.agent.ReadFile(ctx, path)
	if err != nil {
		inst.calls.RUnlock()
		if errors.Is(err, agent.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return nil, err
	}
	// the response streams from the guest, so hold the lock until it's read
	return &unlockOnClose{ReadCloser: rc, unlock: inst.calls.RUnlock}, nil
}

func (m *Manager) WriteFile(ctx context.Context, id, path string, mode uint32, r io.Reader) error {
	return m.agentCall(id, func(a *agent.Client) error { return a.WriteFile(ctx, path, mode, r) })
}

// agentCall runs one request to a running VM's agent, never during a snapshot.
func (m *Manager) agentCall(id string, fn func(*agent.Client) error) error {
	inst, err := m.runningInstance(id)
	if err != nil {
		return err
	}
	inst.calls.RLock()
	defer inst.calls.RUnlock()
	return fn(inst.agent)
}

func (m *Manager) isPaused(id string) bool {
	inst, err := m.instance(id)
	if err != nil {
		return false
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.vm.State == api.StatePaused
}

type unlockOnClose struct {
	io.ReadCloser
	unlock func()
	once   sync.Once
}

func (u *unlockOnClose) Close() error {
	err := u.ReadCloser.Close()
	u.once.Do(u.unlock)
	return err
}

func (m *Manager) Get(id string) (*api.VM, error) {
	inst, err := m.instance(id)
	if err != nil {
		return nil, err
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return m.view(inst), nil
}

func (m *Manager) List() []api.VM {
	m.mu.Lock()
	insts := make([]*instance, 0, len(m.vms))
	for _, inst := range m.vms {
		insts = append(insts, inst)
	}
	m.mu.Unlock()
	out := make([]api.VM, 0, len(insts))
	for _, inst := range insts {
		inst.mu.Lock()
		out = append(out, *m.view(inst))
		inst.mu.Unlock()
	}
	sortVMs(out)
	return out
}

func (m *Manager) ListSnapshots() ([]*api.Snapshot, error) {
	return m.store.ListSnapshots()
}

func (m *Manager) GetSnapshot(id string) (*api.Snapshot, error) {
	sn, err := m.store.GetSnapshot(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
	}
	return sn, err
}

// reserve records a new VM as "creating" and gives it a directory and, if it
// wants a network, a slot. From here on the reconciler can clean it up.
func (m *Manager) reserve(vcpus, memMiB int, withNet bool, snapID string) (*instance, error) {
	if withNet && m.netErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, m.netErr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.MaxVMs > 0 && len(m.vms) >= m.cfg.MaxVMs {
		return nil, fmt.Errorf("%w: at the limit of %d VMs", ErrConflict, m.cfg.MaxVMs)
	}
	vm := api.VM{
		ID:         newID("vm"),
		State:      api.StateCreating,
		Vcpus:      vcpus,
		MemMiB:     memMiB,
		Network:    withNet,
		SnapshotID: snapID,
		CreatedAt:  time.Now(),
	}
	if withNet {
		slot, err := m.store.FreeSlot()
		if err != nil {
			return nil, err
		}
		if slot > network.MaxSlot {
			return nil, fmt.Errorf("%w: out of network slots", ErrConflict)
		}
		vm.Slot = slot
	}
	dir := m.vmDir(vm.ID)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	if err := m.store.InsertVM(&vm); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	inst := &instance{vm: vm, dir: dir}
	m.vms[vm.ID] = inst
	return inst, nil
}

func (m *Manager) launch(ctx context.Context, inst *instance) error {
	ns := ""
	if inst.vm.Network {
		if err := network.Setup(inst.vm.ID, inst.vm.Slot); err != nil {
			return err
		}
		ns = network.Namespace(inst.vm.ID)
	}
	proc, err := firecracker.Launch(ctx, m.cfg.Firecracker, inst.dir, ns)
	if err != nil {
		return err
	}
	inst.proc = proc
	inst.vm.Pid = proc.Pid
	inst.fc = firecracker.NewClient(filepath.Join(inst.dir, firecracker.APISocket))
	inst.agent = agentClient(inst.dir)
	return m.store.UpdateVM(&inst.vm)
}

func agentClient(dir string) *agent.Client {
	return agent.NewClient(filepath.Join(dir, firecracker.VsockSocket))
}

func (m *Manager) markRunning(inst *instance, start time.Time) error {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	inst.vm.State = api.StateRunning
	inst.vm.ReadyMs = msSince(start)
	return m.store.UpdateVM(&inst.vm)
}

// discard undoes a create or restore that failed partway.
func (m *Manager) discard(inst *instance) {
	if err := m.cleanup(inst.vm.ID, inst.vm.Slot, inst.proc); err != nil {
		m.log.Error("cleanup after failed create", "id", inst.vm.ID, "err", err)
		return
	}
	m.mu.Lock()
	delete(m.vms, inst.vm.ID)
	m.mu.Unlock()
}

// cleanup tears down everything a VM might own. Safe to call more than once.
func (m *Manager) cleanup(id string, slot int, proc *firecracker.Process) error {
	dir := m.vmDir(id)
	if proc != nil {
		if err := proc.Kill(); err != nil {
			return err
		}
	}
	// In case the record's pid is stale: anything still running in this dir goes.
	for pid, cwd := range firecracker.FindAll(vmsDir(m.cfg)) {
		if cwd == dir {
			p, _ := firecracker.Adopt(pid, dir)
			if p != nil {
				p.Kill()
			}
		}
	}
	if slot > 0 || m.netErr == nil {
		network.Teardown(id, slot)
	}
	if err := m.removeUnder(vmsDir(m.cfg), dir); err != nil {
		return err
	}
	return m.store.DeleteVM(id)
}

// removeUnder deletes dir only if it is directly inside parent, so a bad
// path like "" or "/" errors out instead of deleting something else.
func (m *Manager) removeUnder(parent, dir string) error {
	rel, err := filepath.Rel(parent, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || strings.Contains(rel, "/") {
		return fmt.Errorf("refusing to remove %q: not directly inside %q", dir, parent)
	}
	return os.RemoveAll(dir)
}

func (m *Manager) instance(id string) (*instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.vms[id]
	if !ok {
		return nil, fmt.Errorf("%w: vm %s", ErrNotFound, id)
	}
	return inst, nil
}

func (m *Manager) runningInstance(id string) (*instance, error) {
	inst, err := m.instance(id)
	if err != nil {
		return nil, err
	}
	inst.mu.Lock()
	state := inst.vm.State
	inst.mu.Unlock()
	if state != api.StateRunning {
		return nil, fmt.Errorf("%w: vm %s is %s", ErrConflict, id, state)
	}
	return inst, nil
}

func (m *Manager) view(inst *instance) *api.VM {
	vm := inst.vm
	if vm.Network && vm.Slot > 0 {
		vm.IP = network.VMIP(vm.Slot).String()
	}
	return &vm
}

func (m *Manager) vmDir(id string) string   { return filepath.Join(vmsDir(m.cfg), id) }
func (m *Manager) snapDir(id string) string { return filepath.Join(snapsDir(m.cfg), id) }
func vmsDir(c Config) string                { return filepath.Join(c.DataDir, "vms") }
func snapsDir(c Config) string              { return filepath.Join(c.DataDir, "snapshots") }

var idEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func newID(prefix string) string {
	b := make([]byte, 5)
	rand.Read(b)
	return prefix + "-" + idEncoding.EncodeToString(b)
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000
}

func consoleTail(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, firecracker.ConsoleLog))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return strings.Join(lines, " | ")
}
