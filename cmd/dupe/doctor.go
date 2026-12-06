package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/x-maues/dupevm/client"
	"github.com/x-maues/dupevm/internal/firecracker"
	"github.com/x-maues/dupevm/internal/fsutil"
	"github.com/x-maues/dupevm/internal/network"
)

// doctor checks everything serve needs, without starting it, and says how
// to fix what's missing.
func doctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	dataDir := fs.String("data", defaultDataDir(), "data dir to check")
	fcBin := fs.String("firecracker", "bin/firecracker", "firecracker binary")
	kernel := fs.String("kernel", "images/vmlinux", "guest kernel")
	rootfs := fs.String("rootfs", "images/rootfs.ext4", "base root filesystem image")
	fs.Parse(args)

	failed := false
	ok := func(format string, a ...any) { fmt.Printf("  ok    "+format+"\n", a...) }
	warn := func(format string, a ...any) { fmt.Printf("  warn  "+format+"\n", a...) }
	fail := func(format string, a ...any) {
		failed = true
		fmt.Printf("  FAIL  "+format+"\n", a...)
	}

	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		ok("linux/amd64")
	} else {
		fail("%s/%s: only linux/amd64 is supported", runtime.GOOS, runtime.GOARCH)
	}

	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		f.Close()
		ok("/dev/kvm is usable")
	} else if os.IsNotExist(err) {
		fail("/dev/kvm missing: enable virtualization in the BIOS, or use a VM with nested virtualization")
	} else {
		fail("can't open /dev/kvm (%v): run `sudo usermod -aG kvm $USER`, then log out and back in", err)
	}

	if _, err := os.Stat(*fcBin); err != nil {
		fail("%s missing: run `make fetch`", *fcBin)
	} else {
		vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := exec.CommandContext(vctx, *fcBin, "--version").Output()
		cancel()
		if err != nil {
			fail("%s doesn't run: %v", *fcBin, err)
		} else {
			ok("%s", strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
		}
	}
	for _, f := range []struct{ path, fix string }{
		{*kernel, "make fetch"},
		{*rootfs, "make rootfs"},
	} {
		if _, err := os.Stat(f.path); err != nil {
			fail("%s missing: run `%s`", f.path, f.fix)
		} else {
			ok("%s", f.path)
		}
	}

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		fail("can't create data dir %s: %v", *dataDir, err)
	} else {
		ok("data dir %s", *dataDir)
		if n := len(filepath.Join(*dataDir, "vms", "vm-xxxxxxxx", firecracker.VsockSocket)); n > 100 {
			fail("data dir path is too long: unix socket paths would be %d bytes (max ~100); use a shorter --data", n)
		}
		if fsutil.SupportsReflink(*dataDir) {
			ok("data dir can reflink: VM disks are copied for free")
		} else {
			warn("data dir can't reflink: every VM gets a full disk copy; scripts/setup-storage.sh fixes this")
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(*dataDir, &st); err == nil {
			free := int64(st.Bavail) * st.Bsize
			if free < 5<<30 {
				warn("only %s free in the data dir; each snapshot needs about the VM's memory size", human(free))
			} else {
				ok("%s free in the data dir", human(free))
			}
		}
	}

	if err := network.Available(); err != nil {
		warn("VM networking (--net) unavailable: %v", err)
	} else {
		ok("VM networking available")
	}

	c := client.New(os.Getenv("DUPE_URL"))
	ictx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if info, err := c.Info(ictx); err == nil {
		ok("daemon running (%d VMs, data dir %s)", info.VMs, info.DataDir)
	} else {
		fmt.Println("  info  daemon not running: start it with `dupe serve`")
	}

	if failed {
		fmt.Println("\nsome checks failed, fix them before running `dupe serve`")
		return 1
	}
	return 0
}
