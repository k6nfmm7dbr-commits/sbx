#!/usr/bin/env bash
# Interrupted-upgrade regressions. Every command that could affect a host is mocked.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d)
trap 'rm -rf -- "$T"' EXIT
export T SBX_ROOT="$T/root" SBX_LOCK="$T/node.lock" PATH="$T/mock:$PATH"
unset SBX_NO_SERVICE SBX_SCRIPT_SHA256 SBX_UPDATE_SHA256 SBX_RELEASE_TAG
mkdir "$T/mock"
rg -v '^main "\$@"$' "$repo/sbx.sh" > "$T/library"
cat > "$T/driver" <<'DRIVER'
#!/usr/bin/env bash
source "$T/library"
init_colors
require_root() { :; }
detect_platform() { INIT_SYS=openrc; }
sbx_host_runtime() { [[ ${SANDBOX:-0} == 0 ]]; }
upgrade_preflight() { :; }
stage_upgrade_binaries() {
  # Kill the transaction owner, not the timeout wrapper.
  export TEST_TXN_PID="$BASHPID"
  [[ ${CRASH:-} != stage ]] || kill -KILL "$BASHPID"
  cp -- "$T/new-core" "$UPGRADE_DIR/stage/sbx-core"
}
setup_services() { printf 'new-unit\n' > "$INIT_DIR/sbx-panel"; }
core_node() { :; }
commit_node() { :; }
fw_apply() { :; }
install_self() { printf 'new-wrapper\n' > "$CMD_PATH"; }
upgrade_health() {
  printf 'health:%s\n' "$*" >> "$T/events"
  [[ ${3:-} != legacy || ${FAIL_HEALTH:-0} == 0 ]]
}
case "$1" in
  update)
    detect_platform
    RELEASE_TAG=v3.0.41
    upgrade_with_lock apply_update --force ;;
  status) shift; upgrade_recovery_status "$@" ;;
  restore) shift; upgrade_recovery_restore "$@" ;;
  reseal)
    # Deliberately repair the checksum of altered, still-untrusted metadata.
    upgrade_inspect && exit 2
    mapfile -d '' -t stored < "$UPGRADE_DIR/paths"
    UPGRADE_MODE=openrc
    upgrade_paths "${stored[6]}" "${stored[10]}"
    d=$(upgrade_manifest | upgrade_hash_stream)
    upgrade_phase dirty "$d" ;;
  *) exit 99 ;;
esac
DRIVER
# BusyBox timeout forks a detached watchdog that retains fd 9 after the
# mock command has exited. Keep the real flock (including contention checks),
# but dispatch these local fixtures synchronously on BusyBox test hosts.
if [[ $(readlink -f "$(command -v timeout)") == */busybox ]]; then
  cat > "$T/mock/timeout" <<'MOCK'
#!/usr/bin/env bash
[[ $1 == -k && $2 == 5 && ( $3 == 45 || $3 == 180 || $3 == 120 ) ]] || exit 92
shift 3
exec "$@"
MOCK
fi
cat > "$T/mock/sync" <<'MOCK'
#!/usr/bin/env bash
set -eu
[[ "$1" == -f && "$2" == "$SBX_ROOT/"* ]] || exit 91
case "$2" in
  */.upgrade-transaction)
    read -r version phase digest < "$2/phase"
    printf 'flush:%s\n' "$phase" >> "$T/events"
    [[ "$phase:${FAIL_COMMIT_FLUSH:-0}" != committed:1 ]]
    ;;
esac
MOCK
cat > "$T/mock/rc-service" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$1" in sing-box|sbx-panel) ;; *) exit 93 ;; esac
case "$2" in
  status)
    [[ ${FAIL_STATUS:-0} == 0 ]] || exit 124
    [[ -f "$T/$1.active" ]] || exit 3 ;;
  stop) printf 'stop:%s\n' "$1" >> "$T/events"; rm -f -- "$T/$1.active" ;;
  start) printf 'start:%s\n' "$1" >> "$T/events"; touch "$T/$1.active" ;;
  *) exit 94 ;;
esac
MOCK
cat > "$T/old-core" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$*" in
  'config-get nodes_file') printf '%s\n' "${CUSTOM_NODES:-$SBX_DIR/custom path/nodes.json}" ;;
  'config-get nft_conf') printf '%s\n' "${SBX_SB_CONF%/*}/custom.conf" ;;
  'config-get db') printf '%s\n' "$SBX_DIR/private-data" ;;
  version) echo 'sbx-core v3.0.41' ;;
  apply) echo 'apply:old' >> "$T/events" ;;
  *) exit 95 ;;
esac
MOCK
cat > "$T/new-core" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$*" in
  'node ports') : ;;
  db-check) : ;;
  config-migrate)
    printf 'migration\n' >> "$T/events"
    printf 'new\n' > "$SBX_CONF"
    printf 'new\n' > "$SBX_DIR/custom path/nodes.json"
    printf 'candidate\n' > "$SBX_DIR/custom path/nodes.json.candidate"
    printf 'new\n' > "${SBX_SB_CONF%/*}/rulesets/cache"
    printf 'new-db\n' > "$SBX_DIR/private-data"
    if [[ ${CRASH:-} == dirty ]]; then kill -KILL "${TEST_TXN_PID:?}"; fi
    # A normal committed update clears its candidate.
    rm -f -- "$SBX_DIR/custom path/nodes.json.candidate" ;;
  *) exec "$T/old-core" "$@" ;;
esac
MOCK
cat > "$T/sing-box" <<'MOCK'
#!/usr/bin/env bash
case "$*" in version) echo 'sing-box version 1.14.3';; "check -c $SBX_SB_CONF") :;; *) exit 96;; esac
MOCK
chmod 755 "$T/mock/"* "$T/old-core" "$T/new-core" "$T/sing-box"
app="$SBX_ROOT/etc/sbx" sb="$SBX_ROOT/etc/sing-box" bin="$SBX_ROOT/usr/local/bin"
j="$app/.upgrade-transaction" discard="$app/.upgrade-transaction-discard"
reset() {
  rm -rf -- "$SBX_ROOT" "$T/sing-box.active" "$T/sbx-panel.active" "$T/events"
  mkdir -p "$app/custom path" "$sb/rulesets" "$bin" "$SBX_ROOT/etc/init.d"
  cp "$T/old-core" "$bin/sbx-core"
  cp "$T/sing-box" "$bin/sing-box"
  printf 'old\n' > "$app/panel.json"
  printf 'old\n' > "$app/custom path/nodes.json"
  chmod 600 "$app/custom path/nodes.json"
  printf 'old\n' > "$sb/rulesets/cache"
  printf 'old\n' > "$sb/config.json"
  cp "$T/library" "$app/sbx.sh"
  printf 'old\n' > "$bin/sbx"
  printf 'old\n' > "$SBX_ROOT/etc/init.d/sing-box"
  printf 'old-db\n' > "$app/private-data"
  touch "$T/sing-box.active"
  : > "$T/events"
}
fail() { cat "$T/out" "$T/events" >&2; printf 'FAIL: %s\n' "$*" >&2; exit 1; }
run() {
  local want="$1" rc=0; shift
  bash "$T/driver" "$@" > "$T/out" 2>&1 || rc=$?
  case "$want:$rc" in ok:0|fail:[1-9]*|busy:75) ;; *) fail "expected $want, got $rc: $*" ;; esac
}
state() { run "$1" status; rg -Fqx "state=$2" "$T/out" || fail "expected state=$2"; }
crash_dirty() {
  reset
  CRASH=dirty run fail update
  state ok dirty
  rg -Fqx 'source-sha256='"$(sha256sum "$T/library" | cut -d' ' -f1)" "$T/out"
  [[ $(<"$app/panel.json") == new && $(<"$j/snapshot/5") == old ]]
  [[ $(stat -c %a "$j") == 700 && $(stat -c %a "$j/paths") == 600 ]]
  [[ $(<"$T/events") == $'flush:staged\nflush:dirty\nstop:sing-box\nmigration' ]] || fail 'dirty must flush before stopping or mutating'
}

reset
state ok none
run ok restore
CRASH=stage run fail update
state ok staged
run ok restore
state ok none
[[ $(<"$app/panel.json") == old && -f "$T/sing-box.active" ]]
printf 'PASS: pre-mutation interruption is cleanup-only\n'

crash_dirty
# Busy is a distinct, immediate result; shared lock covers both commands.
(
  flock -n 9
  run busy status
  run busy restore
) 9>>"$SBX_LOCK"
# An inaccessible manager is not evidence that a listener is inactive.
FAIL_STATUS=1 run fail restore
state ok dirty
[[ $(<"$app/panel.json") == new && -f "$j/snapshot/5" ]]
# The separate access transaction wins, including dangling guard symlinks.
for guard in node-transition.json access-transition.nft; do
  ln -s absent "$app/$guard"
  state ok dirty
  rg -Fqx 'access-recovery=pending' "$T/out"
  run fail restore
  [[ -L "$app/$guard" && $(<"$app/panel.json") == new ]]
  rm -- "$app/$guard"
done
FAIL_HEALTH=1 run fail restore
state ok dirty
[[ $(<"$app/panel.json") == old && -f "$j/snapshot/5" ]]
run ok restore
run ok restore
state ok none
[[ $(<"$app/custom path/nodes.json") == old && $(stat -c %a "$app/custom path/nodes.json") == 600 ]]
[[ $(<"$sb/rulesets/cache") == old && $(<"$app/private-data") == new-db ]]
[[ -f "$T/sing-box.active" && ! -e "$T/sbx-panel.active" && ! -e "$app/custom path/nodes.json.candidate" ]]
rg -Fqx 'health:1 0 legacy' "$T/events"
rg -Fqx 'flush:rolled-back' "$T/events"
printf 'PASS: lock, access precedence, retained snapshot and idempotent restore\n'

crash_dirty
cp -p "$j/snapshot/5" "$T/saved-panel"
rm -- "$j/snapshot/5"
state fail unknown
run fail restore
[[ $(<"$app/panel.json") == new ]]
cp -p "$T/saved-panel" "$j/snapshot/5"
chmod 644 "$j/services"
state fail unknown
chmod 600 "$j/services"
mv -- "$app/custom path/nodes.json" "$T/new-node-state"
ln -s "$T/new-node-state" "$app/custom path/nodes.json"
run fail restore
[[ -L "$app/custom path/nodes.json" && $(<"$T/new-node-state") == new ]]
rm -- "$app/custom path/nodes.json"
mv -- "$T/new-node-state" "$app/custom path/nodes.json"
# Even a structurally sound, re-sealed journal cannot add a path that the
# recorded panel did not actually use.
mapfile -d '' -t paths < "$j/paths"
paths[6]="$app/another.json" paths[7]="$app/another.json.candidate"
printf '%s\0' "${paths[@]}" > "$j/paths"
run ok reseal
state ok dirty
run fail restore
[[ ! -e "$app/another.json" && $(<"$app/panel.json") == new ]]
printf 'PASS: reject incomplete/insecure snapshots, symlinks and re-sealed path substitution\n'

reset
CUSTOM_NODES="$T/outside.json" run fail update
state ok none
CUSTOM_NODES="$app/private-data" run fail update
state ok none
mkdir -m 700 "$j"
printf 'legacy\n' > "$j/paths"
state fail legacy
run fail restore
[[ -f "$j/paths" ]]
printf 'PASS: reject unmanaged/custom DB aliases and preserve legacy journals\n'

reset
FAIL_COMMIT_FLUSH=1 run fail update
state ok committed
run ok restore
state ok none
[[ $(<"$app/panel.json") == new && $(<"$bin/sbx") == new-wrapper ]]
if rg -q '^health:.*legacy|^flush:rolled-back' "$T/events"; then fail 'rollback after committed marker'; fi
mkdir -m 700 "$discard"
printf 'foreign\n' > "$discard/unknown"
state fail unknown
run fail restore
[[ -f "$discard/unknown" ]]
rm -- "$discard/unknown"
state ok cleanup
run ok restore
state ok none
printf 'PASS: committed never rolls back; cleanup tombstone is retryable\n'
