package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// File names inside a VM's directory. Firecracker runs in that directory and
// gets relative paths, so a snapshot restored in another directory finds that
// directory's own disk and sockets.
const (
	APISocket   = "api.sock"
	VsockSocket = "vsock.sock"
	ConsoleLog  = "console.log"
)

type Process struct {
	Pid  int
	Dir  string
	done chan struct{} // closed when we reaped it; nil for adopted processes
}

// Launch starts Firecracker in dir and waits for its API socket.
// netns, if set, runs it inside that network namespace.
func Launch(ctx context.Context, bin, dir, netns string) (*Process, error) {
	args := []string{bin, "--api-sock", APISocket, "--id", filepath.Base(dir), "--level", "Warn"}
	if netns != "" {
		args = append([]string{"ip", "netns", "exec", netns}, args...)
	}
	console, err := os.OpenFile(filepath.Join(dir, ConsoleLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer console.Close()

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Stdout = console
	cmd.Stderr = console
	// New session, so the VM survives the daemon dying. The reconciler
	// adopts it again on the next start.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start firecracker: %w", err)
	}
	p := &Process{Pid: cmd.Process.Pid, Dir: dir, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(p.done)
	}()

	sock := filepath.Join(dir, APISocket)
	for {
		if _, err := os.Stat(sock); err == nil {
			return p, nil
		}
		select {
		case <-p.done:
			return nil, fmt.Errorf("firecracker exited during startup, see %s", filepath.Join(dir, ConsoleLog))
		case <-ctx.Done():
			p.Kill()
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// Adopt wraps an already running Firecracker, e.g. after a daemon restart.
func Adopt(pid int, dir string) (*Process, error) {
	if !IsFirecrackerIn(pid, dir) {
		return nil, fmt.Errorf("pid %d is not firecracker in %s", pid, dir)
	}
	return &Process{Pid: pid, Dir: dir}, nil
}

func (p *Process) Kill() error {
	if !IsFirecrackerIn(p.Pid, p.Dir) {
		return nil // already gone, or the pid got reused: don't touch it
	}
	if err := syscall.Kill(p.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if p.done != nil {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			return fmt.Errorf("firecracker %d did not exit", p.Pid)
		}
		return nil
	}
	for i := 0; i < 500 && IsFirecrackerIn(p.Pid, p.Dir); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func (p *Process) Alive() bool {
	if p.done != nil {
		select {
		case <-p.done:
			return false
		default:
			return true
		}
	}
	return IsFirecrackerIn(p.Pid, p.Dir)
}

// IsFirecrackerIn checks that pid is a firecracker process whose working
// directory is dir. Pids get reused, so a bare pid from the database is
// never trusted on its own.
func IsFirecrackerIn(pid int, dir string) bool {
	if pid <= 0 {
		return false
	}
	cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil || cwd != dir {
		return false
	}
	comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return false
	}
	// zombies keep their cwd link only briefly; check state too
	stat, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if i := strings.LastIndexByte(string(stat), ')'); i > 0 && i+2 < len(stat) && stat[i+2] == 'Z' {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(comm)), "firecracker")
}

// FindAll returns pids of every firecracker process whose working directory
// is somewhere under root. Used to find VMs nobody remembers starting.
func FindAll(root string) map[int]string {
	out := map[int]string{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cwd, err := os.Readlink("/proc/" + e.Name() + "/cwd")
		if err != nil || !strings.HasPrefix(cwd, root+"/") {
			continue
		}
		if IsFirecrackerIn(pid, cwd) {
			out[pid] = cwd
		}
	}
	return out
}
