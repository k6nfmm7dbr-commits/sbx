#!/usr/bin/env bash
# The managed backend, not the installer, owns node commit/rollback.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export SBX_LOCK="$tmp/shared.lock" SB_CONF="$tmp/config.json"
sed -n '/^export SBX_LOCK=/,/^# <<< commit-node-flow/p' "$root/installer-template.sh" > "$tmp/functions"
# shellcheck source=/dev/null
source "$tmp/functions"
err() { echo "$*" >&2; }
warn() { echo "$*" >&2; }
die() { err "$*"; exit 1; }
sbx_host_runtime() { :; }
core_node() {
  [[ "$*" == commit && "$SBX_LOCK_HELD" == 1 && -e /proc/$BASHPID/fd/9 ]]
  return "${MOCK_COMMIT_STATUS:-0}"
}
sbx_lock commit_node
status=0
MOCK_COMMIT_STATUS=7 sbx_lock commit_node || status=$?
[[ "$status" == 7 ]]
[[ ! -e "$SB_CONF.bak" ]]
echo 'PASS: installer delegates managed commit with inherited flock and propagates backend failure'
