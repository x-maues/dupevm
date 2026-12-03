package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/x-maues/dupevm/api"
)

func open(t *testing.T) *Store {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestVMRoundTrip(t *testing.T) {
	s := open(t)
	vm := &api.VM{ID: "vm1", State: api.StateCreating, Vcpus: 2, MemMiB: 256, Network: true, Slot: 3, CreatedAt: time.Now()}
	if err := s.InsertVM(vm); err != nil {
		t.Fatal(err)
	}
	vm.State, vm.Pid, vm.ReadyMs = api.StateRunning, 42, 123.5
	if err := s.UpdateVM(vm); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVM("vm1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != api.StateRunning || got.Pid != 42 || got.Slot != 3 || !got.Network || got.ReadyMs != 123.5 {
		t.Fatalf("got %+v", got)
	}
	s.DeleteVM("vm1")
	if _, err := s.GetVM("vm1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestFreeSlotFillsGaps(t *testing.T) {
	s := open(t)
	for _, slot := range []int{1, 2, 4} {
		s.InsertVM(&api.VM{ID: string(rune('a' + slot)), State: api.StateRunning, Slot: slot, CreatedAt: time.Now()})
	}
	// VMs without a network don't take a slot
	s.InsertVM(&api.VM{ID: "nonet", State: api.StateRunning, CreatedAt: time.Now()})

	got, err := s.FreeSlot()
	if err != nil || got != 3 {
		t.Fatalf("FreeSlot = %d, %v; want 3", got, err)
	}
}

func TestSlotsAreUnique(t *testing.T) {
	s := open(t)
	s.InsertVM(&api.VM{ID: "a", State: api.StateRunning, Slot: 1, CreatedAt: time.Now()})
	if err := s.InsertVM(&api.VM{ID: "b", State: api.StateRunning, Slot: 1, CreatedAt: time.Now()}); err == nil {
		t.Fatal("two VMs got the same slot")
	}
}
