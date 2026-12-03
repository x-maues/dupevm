#!/usr/bin/env bash
# Builds images/rootfs.ext4: a Docker image's filesystem plus dupe-agent,
# packed into an ext4 disk image. Runs mkfs inside a container so file
# ownership comes out right without sudo on the host.
set -euo pipefail
cd "$(dirname "$0")/.."

size="${ROOTFS_SIZE:-1G}"
ctx="$(mktemp -d)"
trap 'rm -rf "$ctx"; [[ -n "${cid:-}" ]] && docker rm -f "$cid" >/dev/null' EXIT

echo "building agent"
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$ctx/dupe-agent" ./cmd/dupe-agent
cp rootfs/Dockerfile "$ctx/"

echo "building image"
docker build -q -t dupevm-rootfs "$ctx" >/dev/null
cid="$(docker create dupevm-rootfs)"

echo "packing ext4 ($size)"
mkdir -p images
docker export "$cid" | docker run --rm -i -v "$PWD/images:/out" alpine:3.20 sh -euc "
  apk add -q --no-progress e2fsprogs
  mkdir /r && tar -xf - -C /r
  rm -f /r/.dockerenv
  echo dupe > /r/etc/hostname
  printf 'nameserver 1.1.1.1\nnameserver 8.8.8.8\n' > /r/etc/resolv.conf
  rm -f /out/rootfs.ext4.tmp
  truncate -s $size /out/rootfs.ext4.tmp
  mkfs.ext4 -q -F -L rootfs -d /r /out/rootfs.ext4.tmp
  chown $(id -u):$(id -g) /out/rootfs.ext4.tmp
  mv /out/rootfs.ext4.tmp /out/rootfs.ext4
"
echo "done: images/rootfs.ext4 ($(du -h --apparent-size images/rootfs.ext4 | cut -f1) apparent, $(du -h images/rootfs.ext4 | cut -f1) on disk)"
