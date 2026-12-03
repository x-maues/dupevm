// Package store keeps VM and snapshot records in SQLite.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/x-maues/dupevm/api"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS vms (
	id          TEXT PRIMARY KEY,
	state       TEXT    NOT NULL,
	pid         INTEGER NOT NULL DEFAULT 0,
	vcpus       INTEGER NOT NULL,
	mem_mib     INTEGER NOT NULL,
	network     INTEGER NOT NULL,
	slot        INTEGER,
	snapshot_id TEXT    NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	ready_ms    REAL    NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS vms_slot ON vms(slot) WHERE slot IS NOT NULL;

CREATE TABLE IF NOT EXISTS snapshots (
	id         TEXT PRIMARY KEY,
	state      TEXT    NOT NULL,
	vm_id      TEXT    NOT NULL,
	vcpus      INTEGER NOT NULL,
	mem_mib    INTEGER NOT NULL,
	network    INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	took_ms    REAL    NOT NULL DEFAULT 0,
	mem_bytes  INTEGER NOT NULL DEFAULT 0,
	disk_bytes INTEGER NOT NULL DEFAULT 0
);
`

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer at a time anyway; one connection avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

const vmCols = `id, state, pid, vcpus, mem_mib, network, slot, snapshot_id, created_at, ready_ms`

func (s *Store) InsertVM(vm *api.VM) error {
	_, err := s.db.Exec(`INSERT INTO vms (`+vmCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		vm.ID, vm.State, vm.Pid, vm.Vcpus, vm.MemMiB, vm.Network, nullSlot(vm.Slot),
		vm.SnapshotID, vm.CreatedAt.UnixMilli(), vm.ReadyMs)
	return err
}

func (s *Store) UpdateVM(vm *api.VM) error {
	res, err := s.db.Exec(`UPDATE vms SET state=?, pid=?, ready_ms=? WHERE id=?`,
		vm.State, vm.Pid, vm.ReadyMs, vm.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetVMState(id string, state api.VMState) error {
	_, err := s.db.Exec(`UPDATE vms SET state=? WHERE id=?`, state, id)
	return err
}

func (s *Store) DeleteVM(id string) error {
	_, err := s.db.Exec(`DELETE FROM vms WHERE id=?`, id)
	return err
}

func (s *Store) GetVM(id string) (*api.VM, error) {
	row := s.db.QueryRow(`SELECT `+vmCols+` FROM vms WHERE id=?`, id)
	vm, err := scanVM(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return vm, err
}

func (s *Store) ListVMs() ([]*api.VM, error) {
	rows, err := s.db.Query(`SELECT ` + vmCols + ` FROM vms ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*api.VM
	for rows.Next() {
		vm, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, vm)
	}
	return out, rows.Err()
}

// FreeSlot returns the lowest network slot no VM is using. Callers hold the
// daemon's lock between this and InsertVM; the unique index backs that up.
func (s *Store) FreeSlot() (int, error) {
	rows, err := s.db.Query(`SELECT slot FROM vms WHERE slot IS NOT NULL ORDER BY slot`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	want := 1
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return 0, err
		}
		if n > want {
			break
		}
		want = n + 1
	}
	return want, rows.Err()
}

type scanner interface{ Scan(...any) error }

func scanVM(r scanner) (*api.VM, error) {
	var vm api.VM
	var slot sql.NullInt64
	var created int64
	err := r.Scan(&vm.ID, &vm.State, &vm.Pid, &vm.Vcpus, &vm.MemMiB, &vm.Network,
		&slot, &vm.SnapshotID, &created, &vm.ReadyMs)
	if err != nil {
		return nil, err
	}
	vm.Slot = int(slot.Int64)
	vm.CreatedAt = time.UnixMilli(created)
	return &vm, nil
}

func nullSlot(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

const snapCols = `id, state, vm_id, vcpus, mem_mib, network, created_at, took_ms, mem_bytes, disk_bytes`

func (s *Store) InsertSnapshot(sn *api.Snapshot) error {
	_, err := s.db.Exec(`INSERT INTO snapshots (`+snapCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		sn.ID, sn.State, sn.VMID, sn.Vcpus, sn.MemMiB, sn.Network, sn.CreatedAt.UnixMilli(),
		sn.TookMs, sn.MemBytes, sn.DiskBytes)
	return err
}

func (s *Store) UpdateSnapshot(sn *api.Snapshot) error {
	_, err := s.db.Exec(`UPDATE snapshots SET state=?, took_ms=?, mem_bytes=?, disk_bytes=? WHERE id=?`,
		sn.State, sn.TookMs, sn.MemBytes, sn.DiskBytes, sn.ID)
	return err
}

func (s *Store) DeleteSnapshot(id string) error {
	_, err := s.db.Exec(`DELETE FROM snapshots WHERE id=?`, id)
	return err
}

func (s *Store) GetSnapshot(id string) (*api.Snapshot, error) {
	sn, err := scanSnapshot(s.db.QueryRow(`SELECT `+snapCols+` FROM snapshots WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sn, err
}

func (s *Store) ListSnapshots() ([]*api.Snapshot, error) {
	rows, err := s.db.Query(`SELECT ` + snapCols + ` FROM snapshots ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*api.Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

func scanSnapshot(r scanner) (*api.Snapshot, error) {
	var sn api.Snapshot
	var created int64
	err := r.Scan(&sn.ID, &sn.State, &sn.VMID, &sn.Vcpus, &sn.MemMiB, &sn.Network,
		&created, &sn.TookMs, &sn.MemBytes, &sn.DiskBytes)
	if err != nil {
		return nil, err
	}
	sn.CreatedAt = time.UnixMilli(created)
	return &sn, nil
}
