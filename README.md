# dupevm

Find the moment a flaky test's failure became inevitable.

A test fails 1 time in 8. You rerun it, it passes. You add logging, it stops
failing. The hard question isn't whether a test is flaky. It's *when* during
the run failure became certain, and what changed at that moment.

Logs show you one run. Rerunning from the start shows you a different run.
What you want is to stop a single run halfway, copy it, and ask: "from
exactly here, how often does this still go wrong?"

That needs a way to copy a running computer. dupevm can do that.

**Status:** early. The forking engine and `dupe flake` work. Finding the
moment a run became doomed is next (see [Roadmap](#roadmap)).

## dupe flake

Run a test many times from one warm state. dupe boots a VM, copies your files
in, runs your setup once, and snapshots it. Every run then starts from a copy
of that snapshot, in parallel. Failing copies stay alive so you can look
inside them.

```
$ dupe flake --count 100 --baseline 10 --put examples/flaky:/work --dir /work \
    --setup 'python3 seed_db.py' -- python3 -m unittest -q test_checkout

Test:        python3 -m unittest -q test_checkout
Runs:        100
Passed:      91
Failed:      9
Failure:     9.0%  (95% interval 4.8% – 16.2%)
Time:        15.1s
Setup:       ran once (4.5s) instead of 100 times
Baseline:    1/10 failed from a fresh boot, 1.8% – 40.4%

Failed runs:
  #13  vm-vpojowog  exit 1    kept      AssertionError: 191979 != 172782 : order total mismatch
  #28  vm-kza7w5zd  exit 1    kept      AssertionError: 191979 != 172782 : order total mismatch
  ...
Kept failing clones are still running: dupe sh vm-vpojowog '...', remove with dupe rm
Logs:        dupe-runs/run-01
```

That's a real run of the example in `examples/flaky` on my laptop (`make
flake-demo` runs it). The test has a timing bug that should fail about 8% of
the time, and 9 of 100 runs did. The interval matters: with 100 runs, "9%"
really means "somewhere between 5% and 16%".

`--baseline 10` also ran the test 10 times from a fresh boot and setup. dupe
warns if clones fail at a clearly different rate than those fresh runs. That
catches state made during setup that every clone shares, like a random
generator seeded once.

## The engine

Underneath, you can boot a Linux VM, set something up in it, then fork it.
Each copy starts exactly where the original was: same files, same memory,
same running processes. Copies are isolated from each other and from the
original.

```sh
./bin/dupe create                  # boots a VM, prints its id
./bin/dupe sh <vm> 'uname -a'
./bin/dupe fork <vm> -n 5          # 5 live copies of that exact state
./bin/dupe ls
./bin/dupe rm --all
```

Commands can also run in the background: `dupe start <vm> -- <cmd>` prints a
job id, `dupe wait <vm> <job>` waits for it. A job that's running when you
fork keeps running in every copy.

On my laptop a new VM is ready in about 0.35s and a snapshot takes about 0.26s.

`examples/fork_race.py` shows the idea on a small scale: it sets up a repo
in one VM, forks one copy per candidate fix, runs the tests in all of them
in parallel, and keeps the one that passes.

## What i want this to be

```
1. record   run the test in a VM, checkpoint it every N seconds,
            repeat until a run fails; keep that run's checkpoints

            c0 ── c1 ── c2 ── c3 ── c4 ── c5 ──▶ FAIL

2. branch   fork each checkpoint into K copies, let each run to the end

            c3 ─┬─ copy ─▶ pass
                ├─ copy ─▶ pass
                ├─ copy ─▶ FAIL
                └─ ...          P(fail | c3) ≈ 3/20

3. tip      find where P(fail) jumps, without testing every checkpoint

4. diff     show what changed in the machine across that jump:
            files, processes, memory
```

Copies from the same checkpoint start bit-for-bit identical. They only
diverge through what happens after the fork: scheduling, timing, fresh
randomness. So the share of copies that fail tells you how close to failure
the run already was at that point.

### The catch

Checkpointing isn't invisible. Pausing a VM for a snapshot (about 260ms
today) shifts timers and thread timing, and that can hide or create the very
bug you're chasing. So the project has to measure this before trusting its
own answers: does checkpointing change how often a test fails, and do copies
behave like runs that were never paused? If it hides some class of bugs,
the README will say which.

## Roadmap

- [x] **Engine:** create, exec, snapshot, restore, fork, crash recovery, cleanup
- [x] `dupe doctor` to check KVM, permissions and images before you start
- [x] `dupe flake`: run a test many times from one warm snapshot
- [ ] Measure how much checkpointing disturbs a test
- [ ] `dupe record`, `dupe tip`, `dupe diff`
- [ ] Shorter snapshot pauses (diff snapshots, XFS)

## How it works

- Each VM is its own [Firecracker](https://github.com/firecracker-microvm/firecracker) process, using KVM.
- A small agent runs inside each VM as PID 1. The host talks to it over vsock
  to run commands and move files. No SSH, no network needed.
- A fork pauses the VM, snapshots its memory and disk, resumes it, and starts
  N new VMs from the snapshot.
- Copies share memory pages until they write to them, so 10 copies cost much
  less than 10 full VMs. Disks are copied with reflinks when the filesystem
  supports it.
- After a fork, each copy reseeds its kernel random generator and resets its
  clock. Otherwise every copy would produce the same "random" values and
  think it's still the moment of the snapshot.
- State lives in SQLite. If the daemon crashes, it cleans up half-made VMs on
  the next start.

## Setup

Needs Linux x86_64 with `/dev/kvm`, Go 1.26+, and Docker (only to build the
VM disk image). No root needed, except for `--net`.

```sh
git clone https://github.com/x-maues/dupevm && cd dupevm
make images    # downloads Firecracker + kernel, builds the disk image
make build
./bin/dupe doctor   # checks KVM access, images and disk, says how to fix what's missing
./bin/dupe serve
```

Then use `./bin/dupe` from another terminal. `./bin/dupe help` lists every
command. `make flake-demo` runs the flaky test example, `make demo` runs the
fork race example, and the Python client is in `sdk/python`.

## Tests

```sh
make test               # unit tests
make test-integration   # boots real VMs
```

## Limits and known issues

- Linux x86_64 with KVM only.
- Random generators seeded inside a program before the fork (Python's
  `random`, for example) have the same state in every copy. Only randomness
  read from the kernel after the fork differs.
- No auth on the API and no jailer yet. Keep it on localhost and don't run
  strangers' code in it.

## Not the goal

- A hosted sandbox for AI agents. Mitos, Daytona and others do that.
  dupevm is a single-machine debugging tool.
- Deterministic replay. Copies are independent, not replays, so the answers
  are probabilities, not certainties.

## License

Apache 2.0
