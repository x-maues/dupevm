#!/usr/bin/env bash
# Downloads Firecracker and a guest kernel into bin/ and images/.
# Versions are pinned and checksummed.
set -euo pipefail
cd "$(dirname "$0")/.."

FC_VERSION="${FC_VERSION:-v1.18.0}"
KERNEL="vmlinux-6.1.188"
KERNEL_CI="firecracker-ci/20261118-6d7cfa9c6b53-0"
KERNEL_SHA256="c7f899cbd24b856bca2a6db1736a48f90b4fe1f75cd3f53e775f36d8e8b00a40"

arch="$(uname -m)"
[[ "$arch" == "x86_64" ]] || { echo "only x86_64 is supported for now" >&2; exit 1; }
mkdir -p bin images

if [[ ! -x bin/firecracker ]] || ! bin/firecracker --version | grep -q "${FC_VERSION#v}"; then
  echo "firecracker $FC_VERSION"
  tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
  base="https://github.com/firecracker-microvm/firecracker/releases/download/$FC_VERSION"
  tgz="firecracker-$FC_VERSION-$arch.tgz"
  curl -fL --retry 3 -o "$tmp/$tgz" "$base/$tgz"
  curl -fsSL -o "$tmp/$tgz.sha256.txt" "$base/$tgz.sha256.txt"
  (cd "$tmp" && sha256sum -c "$tgz.sha256.txt")
  tar -xzf "$tmp/$tgz" -C "$tmp"
  install -m 755 "$tmp/release-$FC_VERSION-$arch/firecracker-$FC_VERSION-$arch" bin/firecracker
  install -m 755 "$tmp/release-$FC_VERSION-$arch/jailer-$FC_VERSION-$arch" bin/jailer
fi

if ! echo "$KERNEL_SHA256  images/vmlinux" | sha256sum -c --status 2>/dev/null; then
  echo "kernel $KERNEL"
  # S3 can stall, so resume and retry instead of starting over
  for i in 1 2 3 4 5; do
    curl -fL -C - --speed-limit 50000 --speed-time 15 -o images/vmlinux.part \
      "https://s3.amazonaws.com/spec.ccfc.min/$KERNEL_CI/$arch/$KERNEL" && break
    echo "retrying ($i)"
  done
  echo "$KERNEL_SHA256  images/vmlinux.part" | sha256sum -c
  mv images/vmlinux.part images/vmlinux
fi

echo "ok: $(bin/firecracker --version | head -1), $KERNEL"
