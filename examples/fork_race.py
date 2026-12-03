"""Fork a VM once per candidate fix, run the tests in every copy in parallel,
and keep the first copy that passes. The fixes are hard-coded so the demo
runs offline.

    python3 examples/fork_race.py
"""

import concurrent.futures as cf
import os
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "sdk", "python"))
from dupevm import Client  # noqa: E402

DURATION_PY = '''
import re

UNITS = {"s": 1, "m": 60, "h": 3600}

def parse_duration(text):
    """'1h30m' -> 5400"""
    total = 0
    for value, unit in re.findall(r"(\\d+)([smh])", text):
        total += int(value) * UNITS[unit]
    return total
'''

TEST_PY = '''
import unittest
from duration import parse_duration

class TestDuration(unittest.TestCase):
    def test_simple(self):
        self.assertEqual(parse_duration("90s"), 90)
        self.assertEqual(parse_duration("1h30m"), 5400)

    def test_days(self):
        self.assertEqual(parse_duration("2d"), 172800)

    def test_garbage_is_rejected(self):
        with self.assertRaises(ValueError):
            parse_duration("ten minutes")

if __name__ == "__main__":
    unittest.main()
'''

# Each candidate is a sed script applied to duration.py.
CANDIDATES = {
    "add-days-only": r's/"h": 3600}/"h": 3600, "d": 86400}/; s/\[smh\]/[smhd]/',
    "raise-on-empty": r's/    return total/    if not total:\n        raise ValueError(text)\n    return total/',
    "days-wrong-value": r's/"h": 3600}/"h": 3600, "d": 8640}/; s/\[smh\]/[smhd]/; s/    return total/    if not total:\n        raise ValueError(text)\n    return total/',
    "full-fix": r's/"h": 3600}/"h": 3600, "d": 86400}/; s/\[smh\]/[smhd]/; s/    return total/    if not total:\n        raise ValueError(text)\n    return total/',
    "strict-fullmatch": r's/"h": 3600}/"h": 3600, "d": 86400}/; s/\[smh\]/[smhd]/; s/    total = 0/    if not re.fullmatch(r"(\\d+[smhd])+", text):\n        raise ValueError(text)\n    total = 0/',
    "noop": r's/x/x/',
}


def run_tests(vm):
    # unittest's exit code is the verdict; don't pipe it through anything
    return vm.exec("python3", "-m", "unittest", "-q", cwd="/work")


def summary(result):
    lines = (result.stdout + result.stderr).strip().splitlines()
    return lines[-1] if lines else ""


def main():
    client = Client()
    t0 = time.time()

    print("1. boot a VM and set up the repo")
    vm = client.create()
    vm.write("/work/duration.py", DURATION_PY)
    vm.write("/work/test_duration.py", TEST_PY)
    print(f"   tests: {summary(run_tests(vm))}")

    print(f"2. fork {len(CANDIDATES)} clones, one per candidate fix")
    t_fork = time.time()
    clones = vm.fork(len(CANDIDATES))
    print(f"   forked in {(time.time() - t_fork) * 1000:.0f} ms")

    def attempt(name, script, clone):
        start = time.time()
        clone.sh(f"cd /work && sed -i '{script}' duration.py")
        r = run_tests(clone)
        return name, clone, r.ok, summary(r), time.time() - start

    print("3. race")
    winner = None
    with cf.ThreadPoolExecutor(len(clones)) as pool:
        futures = [pool.submit(attempt, n, s, c) for (n, s), c in zip(CANDIDATES.items(), clones)]
        for f in cf.as_completed(futures):
            name, clone, ok, line, took = f.result()
            mark = "PASS" if ok else "fail"
            print(f"   {mark}  {name:<18} {took * 1000:5.0f} ms  {clone.id}  {line}")
            if ok and winner is None:
                winner = (name, clone)

    if winner:
        name, clone = winner
        print(f"\nwinner: {name} ({clone.id})")
        print(clone.read("/work/duration.py").decode())
    else:
        print("\nno candidate passed")

    print("4. clean up the losers; the parent never changed")
    for c in clones:
        if not winner or c is not winner[1]:
            c.destroy()
    print(f"   parent still has the original bug: "
          f"{summary(run_tests(vm))}")
    vm.destroy()
    if winner:
        winner[1].destroy()
    print(f"\ntotal {time.time() - t0:.1f}s")


if __name__ == "__main__":
    main()
