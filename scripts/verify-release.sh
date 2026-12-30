#!/usr/bin/env bash
# Print a single digest for the exact ten public files. Never run downloaded code.
set -euo pipefail
export LC_ALL=C
root=$(cd "$(dirname "$0")/.." && pwd)
cd "${1:?candidate directory}"
expected=$({ cat "$root/scripts/release-manifest.txt"; printf '%s\n' sbx.sh sbx.sh.sha256; } | sort)
shopt -s dotglob
[[ $# -ge 1 && $(printf '%s\n' *) == "$expected" ]]
files=(*)
[[ ${#files[@]} == 10 ]]
for file in *; do [[ -f $file && -s $file && ! -L $file ]]; done
cmp sbx.sh "$root/sbx.sh"
grep -Fxq 'SB_VERSION_DEFAULT="1.14.9"' sbx.sh
sha256sum sbx.sh | cmp - sbx.sh.sha256
sha256sum sbx-core-linux-* | cmp - SHA256SUMS
for arch in amd64 arm64 armv7 armv6 386 s390x riscv64; do
  info=$(go version -m "sbx-core-linux-$arch")
  for field in CGO_ENABLED=0 GOOS=linux "GOARCH=${arch%v[67]}"; do
    grep -Fqx $'\tbuild\t'"$field" <<<"$info"
  done
  if [[ $arch == armv? ]]; then
    grep -Eq "GOARM=${arch: -1}(,|$)" <<<"$info"
  fi
done
digest=$(sha256sum * | sha256sum | cut -d' ' -f1)
if (( $# == 2 )); then [[ $digest == "$2" ]]; fi
printf '%s\n' "$digest"
