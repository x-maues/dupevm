package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/client"
	"github.com/x-maues/dupevm/internal/stats"
)

// flake runs a test many times from one warm snapshot: boot, set up once,
// snapshot, then restore a clone per run. Failing clones are kept alive so
// you can look inside them.
func flake(ctx context.Context, c *client.Client, args []string) (int, error) {
	fs := flag.NewFlagSet("flake", flag.ExitOnError)
	count := fs.Int("count", 50, "how many times to run the test")
	parallel := fs.Int("parallel", min(8, runtime.NumCPU()), "runs at the same time")
	setup := fs.String("setup", "", "shell command to run once before the snapshot")
	var puts multiFlag
	fs.Var(&puts, "put", "copy local:remote into the VM before setup (files or directories, repeatable)")
	dir := fs.String("dir", "", "working directory for the test inside the VM (default /root)")
	timeout := fs.Duration("timeout", 10*time.Minute, "a run that takes longer counts as a failure")
	keepFailed := fs.Int("keep-failed", 3, "keep up to this many failing clones alive")
	baseline := fs.Int("baseline", 0, "also run the test this many times from a fresh boot + setup, to check clones behave like fresh runs")
	mem := fs.Int("mem", 0, "memory per VM in MiB (default: daemon's)")
	outRoot := fs.String("out", "dupe-runs", "where to save logs")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: dupe flake [flags] -- <test command> [args...]")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	argv := fs.Args()
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 || *count < 1 || *parallel < 1 {
		fs.Usage()
		return 2, nil
	}

	f := &flakeRun{
		c: c, argv: argv, dir: *dir, timeout: *timeout,
		setup: *setup, puts: puts, mem: *mem, keepFailed: *keepFailed,
	}
	start := time.Now()

	fmt.Fprintln(os.Stderr, "booting and setting up...")
	warm, setupTook, err := f.prepare(ctx)
	if err != nil {
		return 1, err
	}
	snap, err := c.Snapshot(ctx, warm)
	c.DestroyVM(context.WithoutCancel(ctx), warm)
	if err != nil {
		return 1, fmt.Errorf("snapshot: %w", err)
	}
	defer c.DeleteSnapshot(context.WithoutCancel(ctx), snap.ID)
	fmt.Fprintf(os.Stderr, "setup took %s, snapshot %.0fms; running %d clones, %d at a time\n",
		setupTook.Round(100*time.Millisecond), snap.TookMs, *count, *parallel)

	runs := f.runAll(ctx, *count, *parallel, func(ctx context.Context) (string, error) {
		vms, err := c.Restore(ctx, snap.ID, 1)
		if err != nil {
			return "", err
		}
		return vms[0].ID, nil
	})
	took := time.Since(start)

	var base []flakeResult
	if *baseline > 0 && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "running %d baseline runs from a fresh boot...\n", *baseline)
		f.keepFailed = 0
		base = f.runAll(ctx, *baseline, *parallel, func(ctx context.Context) (string, error) {
			id, _, err := f.prepare(ctx)
			return id, err
		})
	}

	out, err := saveRuns(*outRoot, argv, runs, base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dupe: saving logs:", err)
	}
	failed := report(argv, runs, base, setupTook, took, out)
	if ctx.Err() != nil {
		return 130, errors.New("interrupted")
	}
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}

type flakeRun struct {
	c          *client.Client
	argv       []string
	dir        string
	timeout    time.Duration
	setup      string
	puts       []string
	mem        int
	keepFailed int

	mu   sync.Mutex
	kept int
}

type flakeResult struct {
	N          int    `json:"n"`
	VM         string `json:"vm"`
	Outcome    string `json:"outcome"` // pass, fail, timeout, error
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Kept       bool   `json:"kept"`
	Error      string `json:"error,omitempty"`
	Stdout     string `json:"-"`
	Stderr     string `json:"-"`
}

func (r flakeResult) failed() bool { return r.Outcome == "fail" || r.Outcome == "timeout" }

// prepare boots a VM, copies files in and runs setup.
func (f *flakeRun) prepare(ctx context.Context) (string, time.Duration, error) {
	start := time.Now()
	vm, err := f.c.CreateVM(ctx, api.CreateVMRequest{MemMiB: f.mem})
	if err != nil {
		return "", 0, err
	}
	fail := func(err error) (string, time.Duration, error) {
		f.c.DestroyVM(context.WithoutCancel(ctx), vm.ID)
		return "", 0, err
	}
	for i, p := range f.puts {
		if err := putPath(ctx, f.c, vm.ID, p, i); err != nil {
			return fail(fmt.Errorf("--put %s: %w", p, err))
		}
	}
	if f.setup != "" {
		res, err := f.c.Exec(ctx, vm.ID, agent.ExecRequest{Cmd: []string{"sh", "-c", f.setup}, Dir: f.dir})
		if err != nil {
			return fail(fmt.Errorf("setup: %w", err))
		}
		if res.ExitCode != 0 {
			return fail(fmt.Errorf("setup exited %d:\n%s%s", res.ExitCode, res.Stdout, res.Stderr))
		}
	}
	return vm.ID, time.Since(start), nil
}

// runAll runs the test n times, parallel at a time, each in a VM from newVM.
func (f *flakeRun) runAll(ctx context.Context, n, parallel int, newVM func(context.Context) (string, error)) []flakeResult {
	results := make([]flakeResult, n)
	work := make(chan int)
	var wg sync.WaitGroup
	var pmu sync.Mutex
	done, failed := 0, 0
	for range min(parallel, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				r := f.runOne(ctx, i, newVM)
				results[i] = r
				pmu.Lock()
				done++
				if r.failed() {
					failed++
				}
				if isTerminal(os.Stderr) {
					fmt.Fprintf(os.Stderr, "\r  %d/%d done, %d failed ", done, n, failed)
				}
				pmu.Unlock()
			}
		}()
	}
	for i := range n {
		if ctx.Err() != nil {
			break
		}
		work <- i
	}
	close(work)
	wg.Wait()
	if isTerminal(os.Stderr) {
		fmt.Fprintln(os.Stderr)
	}
	return results[:done]
}

func (f *flakeRun) runOne(ctx context.Context, i int, newVM func(context.Context) (string, error)) flakeResult {
	r := flakeResult{N: i + 1}
	id, err := newVM(ctx)
	if err != nil {
		r.Outcome, r.Error = "error", err.Error()
		return r
	}
	r.VM = id
	res, err := f.c.Exec(ctx, id, agent.ExecRequest{Cmd: f.argv, Dir: f.dir, TimeoutMs: int(f.timeout.Milliseconds())})
	switch {
	case err != nil:
		r.Outcome, r.Error = "error", err.Error()
	case res.TimedOut:
		r.Outcome = "timeout"
	case res.ExitCode != 0:
		r.Outcome = "fail"
	default:
		r.Outcome = "pass"
	}
	if res != nil {
		r.ExitCode, r.DurationMs, r.Stdout, r.Stderr = res.ExitCode, res.DurationMs, res.Stdout, res.Stderr
	}
	if r.failed() {
		f.mu.Lock()
		if f.kept < f.keepFailed {
			f.kept++
			r.Kept = true
		}
		f.mu.Unlock()
	}
	if !r.Kept {
		f.c.DestroyVM(context.WithoutCancel(ctx), id)
	}
	return r
}

func report(argv []string, runs, base []flakeResult, setupTook, took time.Duration, out string) int {
	passed, failed, timedOut, errs := tally(runs)
	n := passed + failed
	fmt.Println()
	fmt.Printf("Test:        %s\n", strings.Join(argv, " "))
	fmt.Printf("Runs:        %d\n", n)
	fmt.Printf("Passed:      %d\n", passed)
	if timedOut > 0 {
		fmt.Printf("Failed:      %d  (%d timed out)\n", failed, timedOut)
	} else {
		fmt.Printf("Failed:      %d\n", failed)
	}
	if errs > 0 {
		fmt.Printf("Errors:      %d  (dupe couldn't run the test; not counted)\n", errs)
	}
	lo, hi := stats.Wilson(failed, n)
	if n > 0 {
		fmt.Printf("Failure:     %s  (95%% interval %s – %s)\n", percent(float64(failed)/float64(n)), percent(lo), percent(hi))
	}
	fmt.Printf("Time:        %s\n", took.Round(100*time.Millisecond))
	if n > 1 {
		fmt.Printf("Setup:       ran once (%s) instead of %d times\n", setupTook.Round(100*time.Millisecond), n)
	}

	if len(base) > 0 {
		bp, bf, _, _ := tally(base)
		bn := bp + bf
		blo, bhi := stats.Wilson(bf, bn)
		fmt.Printf("Baseline:    %d/%d failed from a fresh boot, %s – %s\n", bf, bn, percent(blo), percent(bhi))
		if bn > 0 && n > 0 && !stats.Overlap(lo, hi, blo, bhi) {
			fmt.Println("\nwarning: clones and fresh runs fail at clearly different rates. Something")
			fmt.Println("created during setup (a seeded random generator, a cache, a temp file) is")
			fmt.Println("shared by every clone, so clone runs may not be independent of each other.")
		}
	}

	var shown int
	for _, r := range runs {
		if !r.failed() {
			continue
		}
		if shown == 0 {
			fmt.Println("\nFailed runs:")
		}
		if shown++; shown > 10 {
			continue
		}
		state := "destroyed"
		if r.Kept {
			state = "kept"
		}
		what := fmt.Sprintf("exit %d", r.ExitCode)
		if r.Outcome == "timeout" {
			what = "timed out"
		}
		fmt.Printf("  #%-3d %s  %-9s %-9s %s\n", r.N, r.VM, what, state, failureLine(r.Stderr, r.Stdout))
	}
	if shown > 10 {
		fmt.Printf("  ... and %d more\n", shown-10)
	}
	for _, r := range runs {
		if r.Kept {
			fmt.Printf("\nKept failing clones are still running: dupe sh %s '...', remove with dupe rm\n", r.VM)
			break
		}
	}
	if out != "" {
		fmt.Printf("Logs:        %s\n", out)
	}
	return failed
}

func tally(rs []flakeResult) (passed, failed, timedOut, errs int) {
	for _, r := range rs {
		switch r.Outcome {
		case "pass":
			passed++
		case "fail":
			failed++
		case "timeout":
			failed++
			timedOut++
		default:
			errs++
		}
	}
	return
}

// saveRuns writes a summary and a log per failed or errored run into a new
// numbered directory under root.
func saveRuns(root string, argv []string, runs, base []flakeResult) (string, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	var dir string
	for i := 1; ; i++ {
		dir = filepath.Join(root, fmt.Sprintf("run-%02d", i))
		if err := os.Mkdir(dir, 0o755); err == nil {
			break
		} else if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	summary := map[string]any{"cmd": argv, "runs": runs, "baseline": base}
	b, _ := json.MarshalIndent(summary, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), b, 0o644); err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.Outcome == "pass" {
			continue
		}
		log := fmt.Sprintf("run %d on %s: %s, exit %d, %dms\n%s\n--- stdout\n%s\n--- stderr\n%s",
			r.N, r.VM, r.Outcome, r.ExitCode, r.DurationMs, r.Error, r.Stdout, r.Stderr)
		name := fmt.Sprintf("%s-%03d.log", r.Outcome, r.N)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(log), 0o644); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// putPath copies a local file or directory into the VM. Directories go over
// as a tar and get unpacked inside.
func putPath(ctx context.Context, c *client.Client, vm, spec string, n int) error {
	local, remote, ok := strings.Cut(spec, ":")
	if !ok || local == "" || !strings.HasPrefix(remote, "/") {
		return errors.New("want local:/absolute/remote")
	}
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		f, err := os.Open(local)
		if err != nil {
			return err
		}
		defer f.Close()
		return c.WriteFile(ctx, vm, remote, uint32(st.Mode().Perm()), f)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.AddFS(os.DirFS(local)); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	tmp := fmt.Sprintf("/tmp/dupe-put-%d.tar", n)
	if err := c.WriteFile(ctx, vm, tmp, 0o600, &buf); err != nil {
		return err
	}
	res, err := c.Exec(ctx, vm, agent.ExecRequest{Cmd: []string{"sh", "-c", `mkdir -p "$1" && tar -xf "$2" -C "$1" && rm "$2"`, "sh", remote, tmp}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("unpacking: %s", res.Stderr)
	}
	return nil
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func percent(p float64) string { return fmt.Sprintf("%.1f%%", p*100) }

// failureLine picks the line most likely to say what went wrong: the last
// one that mentions an error, else the last non-empty one.
func failureLine(outputs ...string) string {
	var last string
	for _, o := range outputs {
		var errLine string
		for _, l := range strings.Split(o, "\n") {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			last = l
			if strings.Contains(l, "Error") || strings.Contains(l, "Exception") || strings.Contains(l, "panic:") {
				errLine = l
			}
		}
		if errLine != "" {
			last = errLine
		}
		if last != "" {
			break
		}
	}
	if len(last) > 80 {
		last = last[:77] + "..."
	}
	return last
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
