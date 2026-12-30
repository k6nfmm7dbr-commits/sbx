#!/usr/bin/env bash
# Host side: immutable public inputs on a NoCloud CD, no host mounts or SSH.
set -euo pipefail
umask 077
init=$1 artifacts=$(realpath "$2")
scripts=$(realpath "$(dirname "$0")/..")
prior=v3.0.34
# The workflow checkout revision is not a release identifier.
rev=$(sed -nE 's/^APP_VERSION="([0-9.]+)"$/v\1/p' "$artifacts/sbx.sh")
[[ $rev =~ ^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$ ]]
printf '%s\n' v3.0.35 "$rev" | sort -V -C
grep -Fxq 'DIST_PROTOCOL="sbx-release-v1"' "$artifacts/sbx.sh"
grep -Fq -- '--apply-update' "$artifacts/sbx.sh"
case $init in
  systemd)
    image=https://cloud.debian.org/images/cloud/bookworm/20261209-2687/debian-12-genericcloud-amd64-20261209-2687.qcow2
    sha=b2d62a18c4b9101f7c554b23488933d8bd7dffcfc5c0da3126b541601381bab4cd63fd12c75b25dd1cd3fbbcc43a98f796815daedd8f0e73c96e504c047292ab
    suffix=''
    pin=24cadd90f6907ea0c5786a7dd61a3bfc1aa6b6fd0c4455fcf8737b57f6018f33 ;;
  openrc)
    image=https://dl-cdn.alpinelinux.org/alpine/v3.22/releases/cloud/alpine-3.22.6-x86_64-bios-cloudinit-r0.qcow2
    sha=864ad8b9e3d14272d592f380c814c647bb6666fcd5b73c86dc21528da71306a93f2ce29b89ea8e6099b76786bb7835f0e27ca1824ec7f4b0b243160a13ba262d
    suffix=-musl
    pin=c2fb424dcdea87e0e17df60dfc87d42bed3e729c8b5ef01d3343c26ac3509f71 ;;
  *) exit 2 ;;
esac
fetch() { curl -qfsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 15 -m 360 -o "$2" "$1"; }
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
repo=k6nfmm7dbr-commits/sbx
old=seed/web/$repo/releases/download/$prior
new=seed/web/$repo/releases/download/$rev
release=SagerNet/sing-box/releases/download/v1.14.9
mkdir -p "$old" "$new" "seed/web/$release"
for name in sbx.sh sbx.sh.sha256 SHA256SUMS sbx-core-linux-amd64; do
  fetch "https://github.com/$repo/releases/download/$prior/$name" "$old/$name"
  cp "$artifacts/$name" "$new/"
done
(cd "$old" && sha256sum -c -) <<'SUMS'
38c98942f4f7b91bac0807b1518061387627d66652d25c475a38d56bbd8edc68  sbx.sh
a036119da2d52786d712cd6f63c56c4db2cc85a460a84ee26f4300baecec27b9  sbx.sh.sha256
905e55a5e3db192ec975069ae6b2570cad0e2027cf32e052f1e79537fa79deca  SHA256SUMS
fb2b2079cb671da6d2c4b850a31d849166246f31c9b02c3d05ed4b908e7ade7b  sbx-core-linux-amd64
SUMS
archive=sing-box-1.14.9-linux-amd64$suffix.tar.gz
fetch "https://github.com/$release/$archive" "seed/web/$release/$archive"
printf '%s  %s\n' "$pin" "seed/web/$release/$archive" | sha256sum -c -
cp "$scripts/fullinstall_remote.sh" "$scripts/release-vm/bootstrap.sh" seed/
nonce=$(cat /proc/sys/kernel/random/uuid)
printf '%s %s %s %s\n' "$init" "$prior" "$rev" "$nonce" > seed/args
printf 'instance-id: %s\nlocal-hostname: sbx-guest\n' "$nonce" > seed/meta-data
cat >seed/user-data <<'CLOUD'
#cloud-config
ssh_pwauth: false
disable_root: true
growpart: {mode: auto, devices: ['/']}
resize_rootfs: true
runcmd:
  - |
    set -eu
    mkdir -p /run/fixture
    mount -r -t iso9660 /dev/sr0 /run/fixture
    if [ -d /run/systemd/system ]; then
      systemd-run --no-block --property=After=cloud-final.service /bin/sh /run/fixture/bootstrap.sh
    else
      /bin/sh /run/fixture/bootstrap.sh
    fi
CLOUD
xorriso -as mkisofs -quiet -V cidata -r -J -joliet-long -o test.iso seed
fetch "$image" base.qcow2
printf '%s  base.qcow2\n' "$sha" | sha512sum -c -
qemu-img create -q -f qcow2 -F qcow2 -b base.qcow2 disk.qcow2
qemu-img resize disk.qcow2 +6G
trap 'if [[ -f console ]]; then tr -d "\r" < console | grep -E "^GATE: " || :; fi; rm -rf -- "$work"' EXIT
timeout -k 10s 30m qemu-system-x86_64 -accel tcg -cpu max -m 2048 -smp 2 \
  -no-reboot -display none -monitor none -serial file:console -serial file:result \
  -drive file=disk.qcow2,format=qcow2,if=virtio -drive file=test.iso,format=raw,media=cdrom,readonly=on \
  -nic user,model=virtio-net-pci,ipv6=off
tr -d '\r' < result | cmp - <(printf 'PASS %s\n' "$nonce")
