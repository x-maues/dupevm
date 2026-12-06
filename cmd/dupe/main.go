// dupe is both the daemon (dupe serve) and the CLI that talks to it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/client"
)

var version = "dev"

const usage = `dupe - fork running microVMs

Daemon:
  dupe doctor                        check KVM, binaries, images and disk
  dupe serve [flags]                 run the daemon (see dupe serve -h)

VMs:
  dupe create [--vcpus N] [--mem MiB] [--net]
  dupe ls
  dupe exec <vm> [-i] [--timeout 10m] -- <cmd> [args...]   (default timeout 10m, 0 = none)
  dupe sh <vm> [--timeout D] '<cmd>' shorthand for exec <vm> -- sh -c '...'
  dupe start <vm> -- <cmd> [args...] run in the background, prints a job id
  dupe wait <vm> <job>               wait for a job, print its output, exit with its code
  dupe kill <vm> <job>               kill a job and everything it started
  dupe put <vm> <local> <remote>     copy a file into the VM
  dupe get <vm> <remote> [local]     copy a file out (stdout if no local)
  dupe pause <vm> | resume <vm>
  dupe rm <vm>... | rm --all

Snapshots:
  dupe snapshot <vm>
  dupe fork <vm> [-n N] [--keep]     snapshot + restore N copies
  dupe restore <snapshot> [-n N]
  dupe snapshots
  dupe rm-snapshot <snapshot>...

Other:
  dupe info
  dupe flake [flags] -- <test cmd>   run a test many times from one warm snapshot
  dupe bench [flags]                 measure boot, snapshot, restore, fork

Set DUPE_URL to talk to a daemon other than ` + client.DefaultURL + `.
Add --json after any command name for machine readable output.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if cmd == "serve" {
		if err := serve(ctx, args); err != nil {
			fmt.Fprintln(os.Stderr, "dupe:", err)
			os.Exit(1)
		}
		return
	}

	if cmd == "doctor" {
		os.Exit(doctor(ctx, args))
	}

	c := client.New(os.Getenv("DUPE_URL"))
	code, err := run(ctx, c, cmd, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dupe:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

var jsonOut bool

func run(ctx context.Context, c *client.Client, cmd string, args []string) (int, error) {
	args = takeJSONFlag(args)
	switch cmd {
	case "create":
		fs := flag.NewFlagSet("create", flag.ExitOnError)
		vcpus := fs.Int("vcpus", 0, "vCPUs (default: daemon's)")
		mem := fs.Int("mem", 0, "memory in MiB (default: daemon's)")
		net := fs.Bool("net", false, "give the VM a network (daemon must run as root)")
		fs.Parse(args)
		vm, err := c.CreateVM(ctx, api.CreateVMRequest{Vcpus: *vcpus, MemMiB: *mem, Network: *net})
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(vm)
		}
		fmt.Println(vm.ID)
		fmt.Fprintf(os.Stderr, "ready in %.0fms\n", vm.ReadyMs)

	case "ls", "list":
		vms, err := c.ListVMs(ctx)
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(vms)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSTATE\tVCPUS\tMEM\tIP\tFROM\tAGE")
		for _, vm := range vms {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%dM\t%s\t%s\t%s\n", vm.ID, vm.State, vm.Vcpus, vm.MemMiB,
				dash(vm.IP), dash(vm.SnapshotID), time.Since(vm.CreatedAt).Round(time.Second))
		}
		tw.Flush()

	case "exec":
		fs := flag.NewFlagSet("exec", flag.ExitOnError)
		timeout := fs.Duration("timeout", defaultExecTimeout, "kill the command after this long, 0 for no limit")
		interactive := fs.Bool("i", false, "send stdin to the command")
		id, rest := splitID(args)
		fs.Parse(rest)
		argv := fs.Args()
		if len(argv) > 0 && argv[0] == "--" {
			argv = argv[1:]
		}
		if id == "" || len(argv) == 0 {
			return 2, errors.New("usage: dupe exec <vm> [--timeout D] [-i] -- <cmd> [args...]")
		}
		return execCmd(ctx, c, id, argv, *timeout, *interactive)

	case "start":
		fs := flag.NewFlagSet("start", flag.ExitOnError)
		timeout := fs.Duration("timeout", 0, "kill the command after this long, 0 for no limit")
		id, rest := splitID(args)
		fs.Parse(rest)
		argv := fs.Args()
		if len(argv) > 0 && argv[0] == "--" {
			argv = argv[1:]
		}
		if id == "" || len(argv) == 0 {
			return 2, errors.New("usage: dupe start <vm> [--timeout D] -- <cmd> [args...]")
		}
		jobID, err := c.StartJob(ctx, id, agent.ExecRequest{Cmd: argv, TimeoutMs: int(timeout.Milliseconds())})
		if err != nil {
			return 1, err
		}
		fmt.Println(jobID)

	case "wait":
		if len(args) != 2 {
			return 2, errors.New("usage: dupe wait <vm> <job>")
		}
		res, err := c.WaitJob(ctx, args[0], args[1])
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return res.ExitCode, printJSON(res)
		}
		os.Stdout.WriteString(res.Stdout)
		os.Stderr.WriteString(res.Stderr)
		if res.TimedOut {
			fmt.Fprintln(os.Stderr, "dupe: timed out")
		}
		return res.ExitCode, nil

	case "kill":
		if len(args) != 2 {
			return 2, errors.New("usage: dupe kill <vm> <job>")
		}
		if err := c.KillJob(ctx, args[0], args[1]); err != nil {
			return 1, err
		}

	case "sh":
		fs := flag.NewFlagSet("sh", flag.ExitOnError)
		timeout := fs.Duration("timeout", defaultExecTimeout, "kill the command after this long, 0 for no limit")
		id, rest := splitID(args)
		fs.Parse(rest)
		if id == "" || fs.NArg() != 1 {
			return 2, errors.New("usage: dupe sh <vm> [--timeout D] '<shell command>'")
		}
		return execCmd(ctx, c, id, []string{"sh", "-c", fs.Arg(0)}, *timeout, false)

	case "put":
		if len(args) != 3 {
			return 2, errors.New("usage: dupe put <vm> <local> <remote>")
		}
		f, err := os.Open(args[1])
		if err != nil {
			return 1, err
		}
		defer f.Close()
		st, _ := f.Stat()
		return 0, c.WriteFile(ctx, args[0], args[2], uint32(st.Mode().Perm()), f)

	case "get":
		if len(args) < 2 || len(args) > 3 {
			return 2, errors.New("usage: dupe get <vm> <remote> [local]")
		}
		data, err := c.ReadFile(ctx, args[0], args[1])
		if err != nil {
			return 1, err
		}
		if len(args) == 2 {
			_, err = os.Stdout.Write(data)
			return 0, err
		}
		return 0, os.WriteFile(args[2], data, 0o644)

	case "pause", "resume":
		if len(args) != 1 {
			return 2, fmt.Errorf("usage: dupe %s <vm>", cmd)
		}
		f := c.Pause
		if cmd == "resume" {
			f = c.Resume
		}
		vm, err := f(ctx, args[0])
		if err != nil {
			return 1, err
		}
		fmt.Println(vm.ID, vm.State)

	case "rm", "destroy":
		ids := args
		if len(args) == 1 && args[0] == "--all" {
			vms, err := c.ListVMs(ctx)
			if err != nil {
				return 1, err
			}
			ids = nil
			for _, vm := range vms {
				ids = append(ids, vm.ID)
			}
		}
		var errs []error
		for _, id := range ids {
			if err := c.DestroyVM(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, err))
				continue
			}
			fmt.Println(id)
		}
		return 0, errors.Join(errs...)

	case "snapshot":
		if len(args) != 1 {
			return 2, errors.New("usage: dupe snapshot <vm>")
		}
		snap, err := c.Snapshot(ctx, args[0])
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(snap)
		}
		fmt.Println(snap.ID)
		fmt.Fprintf(os.Stderr, "took %.0fms, mem %s, disk %s\n", snap.TookMs, human(snap.MemBytes), human(snap.DiskBytes))

	case "fork":
		fs := flag.NewFlagSet("fork", flag.ExitOnError)
		n := fs.Int("n", 1, "number of copies")
		keep := fs.Bool("keep", false, "keep the snapshot the fork makes")
		id, rest := splitID(args)
		fs.Parse(rest)
		if id == "" {
			return 2, errors.New("usage: dupe fork <vm> [-n N] [--keep]")
		}
		res, err := c.Fork(ctx, id, *n, *keep)
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(res)
		}
		for _, vm := range res.VMs {
			fmt.Printf("%s\t%s\n", vm.ID, dash(vm.IP))
		}
		fmt.Fprintf(os.Stderr, "forked %d from %s in %.0fms (snapshot %s, %.0fms)\n",
			len(res.VMs), id, res.TookMs, res.Snapshot.ID, res.Snapshot.TookMs)

	case "restore":
		fs := flag.NewFlagSet("restore", flag.ExitOnError)
		n := fs.Int("n", 1, "number of copies")
		id, rest := splitID(args)
		fs.Parse(rest)
		if id == "" {
			return 2, errors.New("usage: dupe restore <snapshot> [-n N]")
		}
		start := time.Now()
		vms, err := c.Restore(ctx, id, *n)
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(vms)
		}
		for _, vm := range vms {
			fmt.Println(vm.ID)
		}
		fmt.Fprintf(os.Stderr, "restored %d in %s\n", len(vms), time.Since(start).Round(time.Millisecond))

	case "snapshots":
		snaps, err := c.ListSnapshots(ctx)
		if err != nil {
			return 1, err
		}
		if jsonOut {
			return 0, printJSON(snaps)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tFROM\tMEM\tDISK\tTOOK\tAGE")
		for _, s := range snaps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.0fms\t%s\n", s.ID, s.VMID, human(s.MemBytes), human(s.DiskBytes),
				s.TookMs, time.Since(s.CreatedAt).Round(time.Second))
		}
		tw.Flush()

	case "rm-snapshot":
		var errs []error
		for _, id := range args {
			if err := c.DeleteSnapshot(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, err))
				continue
			}
			fmt.Println(id)
		}
		return 0, errors.Join(errs...)

	case "info":
		info, err := c.Info(ctx)
		if err != nil {
			return 1, err
		}
		return 0, printJSON(info)

	case "flake":
		return flake(ctx, c, args)

	case "bench":
		return 0, bench(ctx, c, args)

	case "help", "-h", "--help":
		fmt.Print(usage)

	default:
		fmt.Fprint(os.Stderr, usage)
		return 2, fmt.Errorf("unknown command %q", cmd)
	}
	return 0, nil
}

func execCmd(ctx context.Context, c *client.Client, id string, argv []string, timeout time.Duration, withStdin bool) (int, error) {
	stdin := ""
	if withStdin {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return 1, err
		}
		stdin = string(b)
	}
	res, err := c.Exec(ctx, id, agent.ExecRequest{Cmd: argv, Stdin: stdin, TimeoutMs: int(timeout.Milliseconds())})
	if err != nil {
		return 1, err
	}
	if jsonOut {
		return res.ExitCode, printJSON(res)
	}
	os.Stdout.WriteString(res.Stdout)
	os.Stderr.WriteString(res.Stderr)
	if res.TimedOut {
		fmt.Fprintf(os.Stderr, "dupe: timed out after %s\n", timeout)
	}
	return res.ExitCode, nil
}

// A command that hangs shouldn't hang the terminal forever.
const defaultExecTimeout = 10 * time.Minute

// splitID lets flags go after the positional id: "fork vm-x -n 3".
func splitID(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func takeJSONFlag(args []string) []string {
	out := args[:0:0]
	for i, a := range args {
		if a == "--" {
			return append(out, args[i:]...)
		}
		if a == "--json" {
			jsonOut = true
			continue
		}
		out = append(out, a)
	}
	return out
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fK", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}
