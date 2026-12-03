#!/usr/bin/env bash
# Removes everything dupevm created: kills its VMs, deletes dupe-* network
# namespaces and DUPE-* iptables chains, and wipes VM and snapshot files.
set -uo pipefail

data="${DUPE_DATA:-$HOME/.local/share/dupevm}"
[[ $EUID -eq 0 ]] && data="${DUPE_DATA:-/var/lib/dupevm}"
echo "data dir: $data"

for pid in $(pgrep -x firecracker); do
  cwd="$(readlink "/proc/$pid/cwd" 2>/dev/null || true)"
  if [[ "$cwd" == "$data/vms/"* ]]; then
    echo "kill firecracker $pid ($cwd)"; kill -9 "$pid"
  fi
done

if [[ $EUID -eq 0 ]]; then
  for ns in $(ip netns list | awk '{print $1}' | grep '^dupe-'); do
    echo "netns $ns"; ip netns delete "$ns"
  done
  for link in $(ip -o link show | awk -F': ' '{print $2}' | cut -d@ -f1 | grep -E '^dupe[0-9]+$'); do
    ip link delete "$link"
  done
  iptables -t nat -D POSTROUTING -j DUPE-POSTROUTING 2>/dev/null
  iptables -t nat -F DUPE-POSTROUTING 2>/dev/null; iptables -t nat -X DUPE-POSTROUTING 2>/dev/null
  iptables -D FORWARD -j DUPE-FORWARD 2>/dev/null
  iptables -F DUPE-FORWARD 2>/dev/null; iptables -X DUPE-FORWARD 2>/dev/null
else
  echo "(not root: skipping network cleanup)"
fi

# not the data dir itself: it may be a mountpoint
rm -rf -- "$data/vms" "$data/snapshots" "$data/dupevm.db" "$data/dupevm.db-wal" "$data/dupevm.db-shm"
echo "clean"
