#!/usr/bin/env bash
# Exercise only sensitive filesystem writes, with synthetic inputs and no services.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
sandbox=$(mktemp -d)
trap 'rm -rf -- "$sandbox"' EXIT
trap 'printf "FAIL: sensitive modes test, line %s\n" "$LINENO" >&2' ERR
rg -U '(?ms)^(sanitize_candidate_route|backup_sb_dir)\(\) \{.*?^\}' "$root/sbx.sh" > "$sandbox/functions"
# shellcheck source=/dev/null
source "$sandbox/functions"
info() { :; }
ok() { :; }
warn() { printf '%s\n' "$*" >&2; }
err() { warn "$@"; }
die() { err "$@"; exit 1; }

umask 000
ROOT="$sandbox/backup-root"
SB_DIR="$ROOT/etc/sing-box"
cand="$sandbox/config.json.candidate"
(umask 077; mkdir -p -- "$SB_DIR")
assert_private() {
  if [[ $(umask) == 0077 && $(stat -c %a -- "$1") == 600 ]]; then return 0; fi
  : > "$sandbox/unsafe-writer"
  return 1
}
assert_clean() {
  ! compgen -G "$1/.sbx-*" >/dev/null
}
# Simulate a chmod that claims success without establishing the required mode.
chmod() {
  if [[ ${MOCK_BAD_MODE:-0} == 1 && $1 == 600 ]]; then
    shift
    command chmod 644 "$@"
  else
    command chmod "$@"
  fi
}
jq() {
  if [[ "$1" != -r ]]; then
    local staged=("$sandbox"/.sbx-route.*/config)
    assert_private "${staged[0]}" || return 1
  fi
  command jq "$@"
}
fixture='{"route":{"final":"missing"},"outbounds":[{"type":"direct","tag":"direct-out"}]}'
(umask 077; printf '%s\n' "$fixture" > "$cand")
if MOCK_BAD_MODE=1 sanitize_candidate_route "$cand" 2>"$sandbox/error"; then exit 1; fi
[[ -s "$sandbox/error" && ! -e "$sandbox/unsafe-writer" && $(<"$cand") == "$fixture" ]]
assert_clean "$sandbox"
sanitize_candidate_route "$cand"
[[ $(command jq -r .route.final "$cand") == direct-out && $(stat -c %a -- "$cand") == 600 ]]
assert_clean "$sandbox"
cp -- "$cand" "$sandbox/expected"
sanitize_candidate_route "$cand"
cmp -s -- "$cand" "$sandbox/expected"
printf '%s\n' '{"route":{"final":"missing"}}' > "$cand"
sanitize_candidate_route "$cand"
command jq -e '.route | has("final") | not' "$cand" >/dev/null
assert_clean "$sandbox"

# Force the same clock tick and verify both archives still survive independently.
date() { printf '%s\n' 20261127-120000; }
tar() {
  if [[ "$1" == -czf ]]; then
    local staged=("$ROOT"/var/backups/.sbx-backup.*/archive.tar.gz)
    assert_private "${staged[0]}" || return 1
    if [[ ${MOCK_TAR_FAIL:-0} == 1 ]]; then printf 'partial'; return 1; fi
  fi
  command tar "$@"
}
printf '%s\n' "$fixture" > "$SB_DIR/config.json"
backup_sb_dir
first=$SB_BACKUP_PATH
backup_sb_dir
[[ "$first" != "$SB_BACKUP_PATH" ]]
for archive in "$first" "$SB_BACKUP_PATH"; do
  [[ $(stat -c %a -- "$archive") == 600 ]]
  [[ $(tar -xOzf "$archive" sing-box/config.json) == "$fixture" ]]
done
if MOCK_TAR_FAIL=1 backup_sb_dir 2>"$sandbox/error"; then exit 1; fi
archives=("$ROOT"/var/backups/*.tar.gz)
[[ -s "$sandbox/error" && -z "$SB_BACKUP_PATH" && ${#archives[@]} == 2 && -f "$SB_DIR/config.json" ]]
assert_clean "$ROOT/var/backups"
[[ $(umask) == 0000 ]]
echo 'PASS: private modes at write time, unsafe candidate refusal, and backup cleanup'
