// Package fsutil has the file helpers dupevm needs for VM disks.
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// CloneFile copies src to dst. On XFS or btrfs it's a reflink (shares blocks
// until written, so it's instant). On ext4 it falls back to a sparse copy.
// The bool reports whether it was a reflink.
func CloneFile(src, dst string) (reflinked bool, err error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	out.Close()
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTTY) {
		os.Remove(dst)
		return false, fmt.Errorf("reflink %s: %w", src, err)
	}
	// cp --sparse keeps the holes; the image is mostly empty.
	os.Remove(dst)
	if out, err := exec.Command("cp", "--sparse=always", src, dst).CombinedOutput(); err != nil {
		return false, fmt.Errorf("copy %s: %v: %s", src, err, out)
	}
	return false, nil
}

// SupportsReflink reports whether dir's filesystem can reflink.
func SupportsReflink(dir string) bool {
	a, err := os.CreateTemp(dir, ".reflink-probe-*")
	if err != nil {
		return false
	}
	defer os.Remove(a.Name())
	a.Write([]byte("x"))
	a.Close()
	b := a.Name() + ".b"
	defer os.Remove(b)
	ok, err := CloneFile(a.Name(), b)
	return err == nil && ok
}

// DiskUsage returns bytes actually allocated to path (not its apparent size).
func DiskUsage(path string) int64 {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return 0
	}
	return st.Blocks * 512
}
