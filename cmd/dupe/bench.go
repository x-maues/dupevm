package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
	"github.com/x-maues/dupevm/client"
	"golang.org/x/sys/unix"
)

// bench drives the daemon through its API and prints a markdown table.
// Memory is PSS, not RSS: a page shared by 10 clones counts 1/10 to each.
func bench(ctx context.Context, c *client.Client, args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	n := fs.Int("n", 20, "samples for boot, snapshot and restore")
	forkSizes := fs.String("fork", "1,10,50", "fork sizes to measure")
	mem := fs.Int("mem", 256, "MiB per VM")
	fs.Parse(args)

	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	var sizes []int
	for _, s := range strings.Split(*forkSizes, ",") {
		k, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || k < 1 {
			return fmt.Errorf("bad fork size %q", s)
		}
		sizes = append(sizes, k)
	}

	var created []string
	defer func() {
		for _, id := range created {
			c.DestroyVM(context.WithoutCancel(ctx), id)
		}
	}()
	create := func() (*api.VM, error) {
		vm, err := c.CreateVM(ctx, api.CreateVMRequest{MemMiB: *mem})
		if err == nil {
			created = append(created, vm.ID)
		}
		return vm, err
	}
	destroy := func(ids ...string) {
		for _, id := range ids {
			c.DestroyVM(ctx, id)
			created = slices.DeleteFunc(created, func(s string) bool { return s == id })
		}
	}

	var rows [][]string
	add := func(name string, samples []float64, note string) {
		rows = append(rows, []string{name, fmtMs(pct(samples, 50)), fmtMs(pct(samples, 99)), strconv.Itoa(len(samples)), note})
		fmt.Fprintf(os.Stderr, "  %-28s p50 %s\n", name, fmtMs(pct(samples, 50)))
	}

	fmt.Fprintln(os.Stderr, "cold boot...")
	var boot []float64
	for range *n {
		vm, err := create()
		if err != nil {
			return err
		}
		boot = append(boot, vm.ReadyMs)
		destroy(vm.ID)
	}
	add("cold boot to agent ready", boot, "kernel boot + init + agent answering")

	parent, err := create()
	if err != nil {
		return err
	}
	// give the parent something in memory, like a real workload would
	if _, err := c.Exec(ctx, parent.ID, agent.ExecRequest{Cmd: []string{"python3", "-c", "import json, sqlite3, http.client"}}); err != nil {
		return err
	}

	fmt.Fprintln(os.Stderr, "snapshot...")
	var snapMs []float64
	var snapMem, snapDisk int64
	for range *n {
		s, err := c.Snapshot(ctx, parent.ID)
		if err != nil {
			return err
		}
		snapMs = append(snapMs, s.TookMs)
		snapMem, snapDisk = s.MemBytes, s.DiskBytes
		c.DeleteSnapshot(ctx, s.ID)
	}
	add("snapshot (pause+write+resume)", snapMs, fmt.Sprintf("mem file %s, disk %s", human(snapMem), human(snapDisk)))

	fmt.Fprintln(os.Stderr, "restore...")
	snap, err := c.Snapshot(ctx, parent.ID)
	if err != nil {
		return err
	}
	var restoreMs []float64
	for range *n {
		vms, err := c.Restore(ctx, snap.ID, 1)
		if err != nil {
			return err
		}
		created = append(created, vms[0].ID)
		restoreMs = append(restoreMs, vms[0].ReadyMs)
		destroy(vms[0].ID)
	}
	c.DeleteSnapshot(ctx, snap.ID)
	add("restore 1 from snapshot", restoreMs, "load + resume + clock/entropy sync")

	var forkRows [][]string
	for _, k := range sizes {
		fmt.Fprintf(os.Stderr, "fork %d...\n", k)
		freeBefore := freeBytes(info.DataDir)
		// keep the snapshot until we've measured disk use, then delete it below
		res, err := c.Fork(ctx, parent.ID, k, true)
		if err != nil {
			return fmt.Errorf("fork %d: %w", k, err)
		}
		var ids []string
		for _, vm := range res.VMs {
			ids = append(ids, vm.ID)
			created = append(created, vm.ID)
		}
		// let each clone actually do something so we measure real sharing
		for _, id := range ids {
			c.Exec(ctx, id, agent.ExecRequest{Cmd: []string{"python3", "-c", "print(1)"}})
		}
		diskUsed := freeBefore - freeBytes(info.DataDir) - res.Snapshot.MemBytes - res.Snapshot.DiskBytes
		var pss, rss int64
		measured := 0
		for _, vm := range res.VMs {
			p, r, err := memOf(vm.Pid)
			if err != nil {
				continue
			}
			pss += p
			rss += r
			measured++
		}
		row := []string{strconv.Itoa(k), fmtMs(res.TookMs), "-", "-", human(max(diskUsed, 0) / int64(k))}
		if measured > 0 {
			row[2] = human(pss / int64(measured))
			row[3] = human(rss / int64(measured))
		}
		forkRows = append(forkRows, row)
		destroy(ids...)
		c.DeleteSnapshot(ctx, res.Snapshot.ID)
	}

	fmt.Printf("\nHost: %s, %d threads, data dir reflink: %v, %d MiB per VM\n\n", cpuModel(), runtime.NumCPU(), info.Reflink, *mem)
	fmt.Println("| Operation | p50 | p99 | n | Notes |")
	fmt.Println("|---|---|---|---|---|")
	for _, r := range rows {
		fmt.Printf("| %s |\n", strings.Join(r, " | "))
	}
	fmt.Println("\n| Fork N | Total time | PSS per clone | RSS per clone | Disk per clone |")
	fmt.Println("|---|---|---|---|---|")
	for _, r := range forkRows {
		fmt.Printf("| %s |\n", strings.Join(r, " | "))
	}
	return nil
}

// memOf reads PSS and RSS of a process from smaps_rollup.
func memOf(pid int) (pss, rss int64, err error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.ParseInt(fields[1], 10, 64)
		switch fields[0] {
		case "Pss:":
			pss = kb * 1024
		case "Rss:":
			rss = kb * 1024
		}
	}
	return pss, rss, sc.Err()
}

func freeBytes(dir string) int64 {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * st.Bsize
}

func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	i := int(float64(len(s)-1) * p / 100)
	return s[i]
}

func fmtMs(ms float64) string {
	if ms < 10 {
		return fmt.Sprintf("%.1f ms", ms)
	}
	return fmt.Sprintf("%.0f ms", ms)
}

func cpuModel() string {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "model name") {
			if _, v, ok := strings.Cut(line, ":"); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return runtime.GOARCH
}
