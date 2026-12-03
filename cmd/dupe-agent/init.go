package main

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

type mount struct {
	source, target, fstype string
	flags                  uintptr
	data                   string
}

var mounts = []mount{
	{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
	{"sysfs", "/sys", "sysfs", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
	{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, "mode=0755"},
	{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"},
	{"tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
	{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=0755"},
	{"tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
}

// runInit does the minimum a PID 1 has to do: mount the pseudo filesystems,
// bring up loopback, start the agent, and reap every orphaned process
// forever. If PID 1 exits the kernel panics, so this never returns.
func runInit() {
	for _, m := range mounts {
		os.MkdirAll(m.target, 0o755)
		err := unix.Mount(m.source, m.target, m.fstype, m.flags, m.data)
		// the kernel already mounts /dev when DEVTMPFS_MOUNT is set
		if err != nil && !errors.Is(err, unix.EBUSY) {
			log.Printf("mount %s: %v", m.target, err)
		}
	}
	os.Symlink("/proc/self/fd", "/dev/fd")
	os.Symlink("pts/ptmx", "/dev/ptmx")

	if err := linkUp("lo"); err != nil {
		log.Printf("loopback: %v", err)
	}
	if b, err := os.ReadFile("/etc/hostname"); err == nil && len(b) > 0 {
		unix.Sethostname(trimNewline(b))
	}
	os.Setenv("PATH", defaultPath)
	os.Setenv("HOME", "/root")

	agentPid := startAgent()
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, 0, nil)
		if err != nil {
			// ECHILD can happen briefly between the agent dying and restarting
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if pid == agentPid {
			log.Printf("agent exited (%v), restarting", ws)
			time.Sleep(100 * time.Millisecond)
			agentPid = startAgent()
		}
	}
}

func startAgent() int {
	cmd := exec.Command("/proc/self/exe")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Printf("start agent: %v", err)
		return -1
	}
	// Deliberately no cmd.Wait(): the reap loop collects it.
	return cmd.Process.Pid
}

func linkUp(name string) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}
