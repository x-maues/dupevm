package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/x-maues/dupevm/internal/daemon"
)

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:7070", "address for the HTTP API")
	dataDir := fs.String("data", defaultDataDir(), "where VMs, snapshots and the database live")
	fcBin := fs.String("firecracker", "bin/firecracker", "firecracker binary")
	kernel := fs.String("kernel", "images/vmlinux", "guest kernel")
	rootfs := fs.String("rootfs", "images/rootfs.ext4", "base root filesystem image")
	vcpus := fs.Int("vcpus", 1, "default vCPUs per VM")
	mem := fs.Int("mem", 256, "default memory per VM in MiB")
	maxVMs := fs.Int("max-vms", 64, "refuse to run more VMs than this")
	debug := fs.Bool("debug", false, "log every request")
	fs.Parse(args)

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	// Firecracker runs inside each VM's own directory, so every path we hand
	// it has to be absolute.
	abs := func(p *string) error {
		a, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = a
		return nil
	}
	for _, p := range []*string{dataDir, fcBin, kernel, rootfs} {
		if err := abs(p); err != nil {
			return err
		}
	}

	m, err := daemon.New(daemon.Config{
		DataDir:     *dataDir,
		Firecracker: *fcBin,
		Kernel:      *kernel,
		Rootfs:      *rootfs,
		Vcpus:       *vcpus,
		MemMiB:      *mem,
		MaxVMs:      *maxVMs,
		BootTimeout: 30 * time.Second,
	}, log)
	if err != nil {
		return err
	}
	defer m.Close()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: daemon.Handler(m, log, version)}
	log.Info("listening", "addr", ln.Addr().String(), "data", *dataDir)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// VMs keep running on purpose; the next start re-adopts them.
	log.Info("shutting down, VMs keep running")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// defaultDataDir matches what scripts/setup-storage.sh and nuke.sh use.
func defaultDataDir() string {
	if d := os.Getenv("DUPE_DATA"); d != "" {
		return d
	}
	if os.Geteuid() == 0 {
		return "/var/lib/dupevm"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dupe: no home dir, using ./data")
		return "data"
	}
	return filepath.Join(home, ".local", "share", "dupevm")
}
