#!/usr/bin/env bash
# Runs a flaky checkout test 100 times from one warm snapshot.
# Needs the daemon running in another terminal: ./bin/dupe serve
set -euo pipefail
cd "$(dirname "$0")/.."

[[ -x bin/dupe ]] || make build
if ! bin/dupe info >/dev/null 2>&1; then
  echo "the daemon isn't running. Start it in another terminal: ./bin/dupe serve" >&2
  exit 1
fi

# The setup (seeding a 3M-row sqlite db) takes a few seconds and runs once.
# Every run after that starts from the snapshot taken right after it.
bin/dupe flake \
  --count "${COUNT:-100}" \
  --baseline "${BASELINE:-5}" \
  --put examples/flaky:/work \
  --dir /work \
  --setup 'python3 seed_db.py' \
  -- python3 -m unittest -q test_checkout \
  || true  # flake exits 1 when any run fails, which is the point here
