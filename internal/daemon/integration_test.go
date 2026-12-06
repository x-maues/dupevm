//go:build integration

// These tests boot real Firecracker VMs, so they need /dev/kvm and the
// images from `make images`. Run with: make test-integration
package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/internal/firecracker"
	"github.com/x-maues/dupevm/internal/network"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		t.Skip("no access to /dev/kvm")
	} else {
		f.Close()
	}
	root, _ := filepath.Abs("../..")
	cfg := Config{
		// short path: unix sockets live under here
		DataDir:     filepath.Join(os.TempDir(), "dupe-test-"+strconv.Itoa(os.Getpid())),
		Firecracker: filepath.Join(root, "bin/firecracker"),
		Kernel:      filepath.Join(root, "images/vmlinux"),
		Rootfs:      filepath.Join(root, "images/rootfs.ext4"),
		Vcpus:       1,
		MemMiB:      128,
		MaxVMs:      64,
		BootTimeout: 30 * time.Second,
	}
	for _, f := range []string{cfg.Firecracker, cfg.Kernel, cfg.Rootfs} {
		if _, err := os.Stat(f); err != nil {
			t.Skipf("missing %s, run make images", f)
		}
	}
	t.Cleanup(func() { os.RemoveAll(cfg.DataDir) })
	return cfg
}

func newManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	m, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, vm := range m.List() {
			m.Destroy(context.Background(), vm.ID)
		}
		m.Close()
	})
	return m
}

func sh(t *testing.T, m *Manager, id, script string) string {
	t.Helper()
	res, err := m.Exec(context.Background(), id, agent.ExecRequest{Cmd: []string{"sh", "-c", script}, TimeoutMs: 10000})
	if err != nil {
		t.Fatalf("exec %q: %v", script, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exec %q: exit %d: %s", script, res.ExitCode, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

func TestCreateExecDestroy(t *testing.T) {
	m := newManager(t, testConfig(t))
	ctx := context.Background()
	vm, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := sh(t, m, vm.ID, "uname -s"); got != "Linux" {
		t.Fatalf("uname = %q", got)
	}
	res, _ := m.Exec(ctx, vm.ID, agent.ExecRequest{Cmd: []string{"sh", "-c", "echo oops >&2; exit 3"}})
	if res.ExitCode != 3 || strings.TrimSpace(res.Stderr) != "oops" {
		t.Fatalf("got %+v", res)
	}
	res, _ = m.Exec(ctx, vm.ID, agent.ExecRequest{Cmd: []string{"sleep", "10"}, TimeoutMs: 200})
	if !res.TimedOut {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if err := m.Destroy(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.vmDir(vm.ID)); !os.IsNotExist(err) {
		t.Fatal("vm dir still exists")
	}
}

// A process started before the snapshot keeps running after restore, with
// its memory intact, even though the original VM is gone.
func TestSnapshotRestoreContinuesProcess(t *testing.T) {
	m := newManager(t, testConfig(t))
	ctx := context.Background()
	vm, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sh(t, m, vm.ID, `nohup sh -c 'i=0; while true; do i=$((i+1)); echo $i > /tmp/n; sleep 0.05; done' >/dev/null 2>&1 &`)
	time.Sleep(300 * time.Millisecond)
	before, _ := strconv.Atoi(sh(t, m, vm.ID, "cat /tmp/n"))

	snap, err := m.Snapshot(ctx, vm.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.Destroy(ctx, vm.ID)

	vms, err := m.Restore(ctx, snap.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	after, _ := strconv.Atoi(sh(t, m, vms[0].ID, "cat /tmp/n"))
	if after <= before {
		t.Fatalf("counter didn't advance after restore: before=%d after=%d", before, after)
	}
	// /tmp is a tmpfs: it only survives because guest memory did.
}

func TestForkIsolation(t *testing.T) {
	m := newManager(t, testConfig(t))
	ctx := context.Background()
	parent, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sh(t, m, parent.ID, "echo from-parent > /root/inherited")

	res, err := m.Fork(ctx, parent.ID, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	if snaps, _ := m.ListSnapshots(); len(snaps) != 0 {
		t.Errorf("fork left %d snapshots behind", len(snaps))
	}
	randoms := map[string]bool{}
	for _, c := range res.VMs {
		sh(t, m, c.ID, "echo "+c.ID+" > /root/mine")
		randoms[sh(t, m, c.ID, "head -c 16 /dev/urandom | od -An -tx1")] = true
	}
	for _, c := range res.VMs {
		if got := sh(t, m, c.ID, "cat /root/mine"); got != c.ID {
			t.Errorf("%s sees %q: writes leaked between clones", c.ID, got)
		}
		if got := sh(t, m, c.ID, "cat /root/inherited"); got != "from-parent" {
			t.Errorf("%s lost the parent's file: %q", c.ID, got)
		}
	}
	if len(randoms) != len(res.VMs) {
		t.Errorf("clones share RNG state: %d distinct outputs from %d clones", len(randoms), len(res.VMs))
	}
	if got := sh(t, m, parent.ID, "ls /root"); strings.Contains(got, "mine") {
		t.Error("clone writes showed up in the parent")
	}
}

func TestForkKeepsSnapshotWhenAsked(t *testing.T) {
	cfg := testConfig(t)
	m := newManager(t, cfg)
	ctx := context.Background()
	parent, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Fork(ctx, parent.ID, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetSnapshot(res.Snapshot.ID); err != nil {
		t.Fatalf("snapshot gone despite keep: %v", err)
	}
	// and it still restores
	vms, err := m.Restore(ctx, res.Snapshot.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{parent.ID, res.VMs[0].ID, vms[0].ID} {
		m.Destroy(ctx, id)
	}
	m.DeleteSnapshot(res.Snapshot.ID)
	assertClean(t, m, cfg)
}

// An exec that is running while its VM gets snapshotted used to hang forever,
// because the snapshot resets the vsock connection it was waiting on.
func TestExecSurvivesSnapshot(t *testing.T) {
	m := newManager(t, testConfig(t))
	ctx := context.Background()
	vm, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	type out struct {
		res *agent.ExecResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := m.Exec(ctx, vm.ID, agent.ExecRequest{Cmd: []string{"sh", "-c", "sleep 2; echo finished"}})
		done <- out{res, err}
	}()
	time.Sleep(500 * time.Millisecond)
	if _, err := m.Snapshot(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-done:
		if o.err != nil || strings.TrimSpace(o.res.Stdout) != "finished" {
			t.Fatalf("exec across snapshot: %+v, %v", o.res, o.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("exec hung across the snapshot")
	}
}

// A job running at fork time keeps running in every clone, and each clone's
// copy sees that clone's own changes.
func TestJobContinuesInClones(t *testing.T) {
	m := newManager(t, testConfig(t))
	ctx := context.Background()
	vm, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	job, err := m.StartJob(ctx, vm.ID, agent.ExecRequest{Cmd: []string{"sh", "-c", "sleep 2; cat /root/who"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Fork(ctx, vm.ID, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	all := append([]api.VM{*vm}, res.VMs...)
	for _, v := range all {
		sh(t, m, v.ID, "echo "+v.ID+" > /root/who")
	}
	for _, v := range all {
		st, err := m.Job(ctx, v.ID, job.ID, 30*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", v.ID, err)
		}
		if st.Running || strings.TrimSpace(st.Result.Stdout) != v.ID {
			t.Errorf("%s: job gave %+v, want its own id", v.ID, st.Result)
		}
	}
}

// A destroy whose cleanup fails must leave the VM in "destroying", and a
// second destroy must finish the job.
func TestDestroyRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission trick used here")
	}
	cfg := testConfig(t)
	m := newManager(t, cfg)
	ctx := context.Background()
	vm, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// make the vm dir's files undeletable so cleanup fails
	dir := m.vmDir(vm.ID)
	os.Chmod(dir, 0o500)
	if err := m.Destroy(ctx, vm.ID); err == nil {
		t.Fatal("destroy succeeded, expected it to fail")
	}
	got, err := m.Get(vm.ID)
	if err != nil || got.State != api.StateDestroying {
		t.Fatalf("after failed destroy: %+v, %v; want state destroying", got, err)
	}
	os.Chmod(dir, 0o755)
	if err := m.Destroy(ctx, vm.ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := m.Destroy(ctx, vm.ID); err == nil {
		t.Error("destroying a gone VM should be not found")
	}
	assertClean(t, m, cfg)
}

// Create and destroy over and over, then check nothing was left behind.
// DUPE_LEAK_N sets the number of cycles (default 50, make leak-test uses 1000).
func TestNoLeaks(t *testing.T) {
	cfg := testConfig(t)
	m := newManager(t, cfg)
	ctx := context.Background()
	n := 50
	if v, err := strconv.Atoi(os.Getenv("DUPE_LEAK_N")); err == nil {
		n = v
	}
	fdsBefore := countFDs()
	parent, err := m.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := m.Snapshot(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		// alternate cold boots and restores, they take different paths
		var id string
		if i%2 == 0 {
			vm, err := m.Create(ctx, api.CreateVMRequest{})
			if err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
			id = vm.ID
		} else {
			vms, err := m.Restore(ctx, snap.ID, 1)
			if err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
			id = vms[0].ID
		}
		if err := m.Destroy(ctx, id); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	m.Destroy(ctx, parent.ID)
	m.DeleteSnapshot(snap.ID)

	assertClean(t, m, cfg)
	// the http transports can hold a few idle conns; a leak would be ~n
	if after := countFDs(); after > fdsBefore+10 {
		t.Errorf("fd leak: %d open before, %d after %d cycles", fdsBefore, after, n)
	}
}

// Simulates the daemon dying mid-operation: a VM stuck in "creating", a
// stray firecracker nobody recorded, and an unfinished snapshot. A fresh
// manager must adopt the healthy VM and remove everything else.
func TestReconcileAfterCrash(t *testing.T) {
	cfg := testConfig(t)
	ctx := context.Background()
	m1 := newManager(t, cfg)
	healthy, err := m1.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	halfBuilt, err := m1.Create(ctx, api.CreateVMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m1.store.SetVMState(halfBuilt.ID, api.StateCreating)

	strayDir := filepath.Join(vmsDir(cfg), "vm-stray")
	os.Mkdir(strayDir, 0o755)
	stray, err := firecracker.Launch(ctx, cfg.Firecracker, strayDir, "")
	if err != nil {
		t.Fatal(err)
	}
	snapDir := filepath.Join(snapsDir(cfg), "snap-unfinished")
	os.Mkdir(snapDir, 0o755)
	m1.store.InsertSnapshot(&api.Snapshot{ID: "snap-unfinished", State: api.SnapshotCreating, CreatedAt: time.Now()})

	// "crash": drop m1 without cleaning anything up
	m1.store.Close()
	m1.vms = map[string]*instance{}

	m2 := newManager(t, cfg)
	if vms := m2.List(); len(vms) != 1 || vms[0].ID != healthy.ID {
		t.Fatalf("after reconcile: %+v, want only %s", vms, healthy.ID)
	}
	if got := sh(t, m2, healthy.ID, "echo hi"); got != "hi" {
		t.Fatal("adopted VM doesn't answer")
	}
	if firecracker.IsFirecrackerIn(stray.Pid, strayDir) {
		t.Error("stray firecracker still running")
	}
	for _, p := range []string{strayDir, m2.vmDir(halfBuilt.ID), snapDir} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
	if _, err := m2.store.GetSnapshot("snap-unfinished"); err == nil {
		t.Error("unfinished snapshot still recorded")
	}
	m2.Destroy(ctx, healthy.ID)
	assertClean(t, m2, cfg)
}

func assertClean(t *testing.T, m *Manager, cfg Config) {
	t.Helper()
	if procs := firecracker.FindAll(vmsDir(cfg)); len(procs) > 0 {
		t.Errorf("leaked firecracker processes: %v", procs)
	}
	if entries, _ := os.ReadDir(vmsDir(cfg)); len(entries) > 0 {
		t.Errorf("leaked %d vm dirs", len(entries))
	}
	if entries, _ := os.ReadDir(snapsDir(cfg)); len(entries) > 0 {
		t.Errorf("leaked %d snapshot dirs", len(entries))
	}
	if vms, _ := m.store.ListVMs(); len(vms) > 0 {
		t.Errorf("leaked %d vm rows", len(vms))
	}
	if m.netErr == nil {
		if ns := network.ListNamespaces(); len(ns) > 0 {
			t.Errorf("leaked network namespaces: %v", ns)
		}
	}
}

func countFDs() int {
	entries, _ := os.ReadDir("/proc/self/fd")
	return len(entries)
}
