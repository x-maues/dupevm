package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/internal/firecracker"
	"github.com/x-maues/dupevm/internal/network"
)

// reconcile runs once at startup. It compares the database with what is
// actually on the machine (processes, directories, network namespaces):
// live VMs are adopted, half-built or dead ones are cleaned up, and anything
// without a record is removed.
func (m *Manager) reconcile() error {
	vms, err := m.store.ListVMs()
	if err != nil {
		return err
	}
	var adopted, cleaned int
	for _, vm := range vms {
		dir := m.vmDir(vm.ID)
		if vm.State == api.StateRunning || vm.State == api.StatePaused {
			if proc, err := firecracker.Adopt(vm.Pid, dir); err == nil {
				m.vms[vm.ID] = &instance{
					vm:    *vm,
					dir:   dir,
					proc:  proc,
					fc:    firecracker.NewClient(filepath.Join(dir, firecracker.APISocket)),
					agent: agentClient(dir),
				}
				adopted++
				continue
			}
			m.log.Warn("vm died while the daemon was down", "id", vm.ID)
		}
		// creating or destroying means we crashed mid-operation; the VM
		// can't be trusted either way, so finish it off.
		if err := m.cleanup(vm.ID, vm.Slot, nil); err != nil {
			m.log.Error("cleanup", "id", vm.ID, "err", err)
			continue
		}
		cleaned++
	}

	// Firecracker processes in our data dir that belong to no adopted VM.
	for pid, cwd := range firecracker.FindAll(vmsDir(m.cfg)) {
		if _, ok := m.vms[filepath.Base(cwd)]; ok {
			continue
		}
		if p, err := firecracker.Adopt(pid, cwd); err == nil {
			m.log.Warn("killing orphan firecracker", "pid", pid, "dir", cwd)
			p.Kill()
			cleaned++
		}
	}

	// Directories with no VM behind them.
	entries, _ := os.ReadDir(vmsDir(m.cfg))
	for _, e := range entries {
		if _, ok := m.vms[e.Name()]; !ok {
			m.log.Warn("removing orphan vm dir", "dir", e.Name())
			m.removeUnder(vmsDir(m.cfg), m.vmDir(e.Name()))
			cleaned++
		}
	}

	// Network namespaces with no VM behind them.
	if m.netErr == nil {
		for _, ns := range network.ListNamespaces() {
			id := strings.TrimPrefix(ns, network.Prefix)
			if _, ok := m.vms[id]; !ok {
				m.log.Warn("removing orphan netns", "ns", ns)
				network.Teardown(id, 0)
				cleaned++
			}
		}
	}

	// Snapshots that never finished, or whose files are gone.
	snaps, err := m.store.ListSnapshots()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, sn := range snaps {
		_, statErr := os.Stat(filepath.Join(m.snapDir(sn.ID), "mem"))
		if sn.State != api.SnapshotReady || statErr != nil {
			m.log.Warn("removing incomplete snapshot", "id", sn.ID)
			m.removeUnder(snapsDir(m.cfg), m.snapDir(sn.ID))
			m.store.DeleteSnapshot(sn.ID)
			cleaned++
			continue
		}
		known[sn.ID] = true
	}
	entries, _ = os.ReadDir(snapsDir(m.cfg))
	for _, e := range entries {
		if !known[e.Name()] {
			m.log.Warn("removing orphan snapshot dir", "dir", e.Name())
			m.removeUnder(snapsDir(m.cfg), m.snapDir(e.Name()))
			cleaned++
		}
	}

	m.log.Info("reconciled", "adopted", adopted, "cleaned", cleaned)
	return nil
}

func sortVMs(vms []api.VM) {
	slices.SortFunc(vms, func(a, b api.VM) int { return a.CreatedAt.Compare(b.CreatedAt) })
}
