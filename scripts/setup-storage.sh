#!/usr/bin/env bash
# Puts the dupevm data dir on an XFS filesystem so VM disks can be reflinked.
#
# ext4 (the default on most distros) can't reflink, so every VM gets a full
# copy of its disk. This creates a sparse file, formats it XFS and loop-mounts
# it over the data dir. Nothing is partitioned and /etc/fstab is not touched:
# after a reboot, run this script again to remount.
#
#   scripts/setup-storage.sh            # 20G at ~/.local/share/dupevm
#   SIZE=50G scripts/setup-storage.sh
#   scripts/setup-storage.sh --unmount
set -euo pipefail

data="${DUPE_DATA:-$HOME/.local/share/dupevm}"
img="${DUPE_IMG:-$HOME/.local/share/dupevm.xfs}"
size="${SIZE:-20G}"

if [[ "${1:-}" == "--unmount" ]]; then
  sudo umount "$data"
  echo "unmounted $data (image kept at $img)"
  exit 0
fi

if mountpoint -q "$data"; then
  echo "$data is already mounted:"; findmnt "$data"; exit 0
fi
if [[ -d "$data" && -n "$(ls -A "$data" 2>/dev/null)" ]]; then
  echo "$data is not empty. Stop the daemon and move it aside first:" >&2
  echo "  mv $data $data.old" >&2
  exit 1
fi

if [[ ! -f "$img" ]]; then
  echo "creating $size image at $img"
  truncate -s "$size" "$img"
  mkfs.xfs -q -m reflink=1 "$img"
fi
mkdir -p "$data"
echo "mounting (needs sudo)"
sudo mount -o loop "$img" "$data"
sudo chown "$(id -u):$(id -g)" "$data"
findmnt "$data"
