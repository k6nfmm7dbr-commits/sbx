#!/usr/bin/env bash
# Exercise the production shell functions with temporary files and mocked runtime commands.
set -Eeuo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
fixture_tmp="$tmp"
trap 'command rm -rf -- "$fixture_tmp"' EXIT
trap 'printf "FAIL: line %s: %s\n" "$LINENO" "$BASH_COMMAND" >&2' ERR
if [[ "${SBX_ROOT:-}" == /tmp/sbx-test ]]; then
  mkdir -m 0700 -- "$SBX_ROOT"  # fail if the path already exists
  trap 'command rm -rf -- "$fixture_tmp" /tmp/sbx-test' EXIT
else
  export SBX_ROOT="$tmp/root"
fi
unset SBX_LOCK SBX_NO_SERVICE SBX_RESOLV_CONF SBX_RESOLVCONF_HEAD
rg -v '^main "\$@"$' "$repo/sbx.sh" > "$tmp/library.sh"
# shellcheck source=/dev/null
source "$tmp/library.sh"
init_colors

calls="$tmp/calls"
: > "$calls"
record() { printf '%s\n' "$*" >> "$calls"; }
sysctl() { record "sysctl $*"; [[ "$1" != -n ]] || printf '%s\n' "${accounting:-1}"; }
modprobe() { record "modprobe $*"; }
systemctl() { record "systemctl $*"; [[ "$1" != is-active || "${resolved_active:-0}" == 1 ]]; }
resolvconf() { record "resolvconf $*"; }
rc-update() { record "rc-update $*"; }
rc-service() { record "rc-service $*"; }
iptables() { record "iptables $*"; return 1; }
ip6tables() { record "ip6tables $*"; return 1; }
fake_core() { record "sbx-core $*"; }
# Do not let a regression in uninstall delete a non-fixture path.
rm() {
  local arg
  for arg; do
    case "$arg" in -*) ;; "$fixture_tmp"/*|"$SBX_ROOT"/*) ;; *) record "unexpected deletion: $arg"; return 1 ;; esac
  done
  command rm "$@"
}

ensure_conntrack_acct
rg -Fxq 'net.netfilter.nf_conntrack_acct = 1' "$CONNTRACK_SYSCTL_CONF"
rm -- "$CONNTRACK_SYSCTL_CONF"
SBX_NO_SERVICE=1 ensure_conntrack_acct
[[ -f "$CONNTRACK_SYSCTL_CONF" && ! -s "$calls" ]]
(
  ROOT=""
  CONNTRACK_SYSCTL_CONF="$tmp/live/sysctl.d/conntrack.conf"
  mkdir -p -- "${CONNTRACK_SYSCTL_CONF%/*}"
  SBX_NO_SERVICE=1 ensure_conntrack_acct
  [[ ! -e "$CONNTRACK_SYSCTL_CONF" && ! -s "$calls" ]]
  ensure_conntrack_acct
  [[ $(<"$calls") == 'sysctl -n net.netfilter.nf_conntrack_acct' && ! -e "$CONNTRACK_SYSCTL_CONF" ]]
)
: > "$calls"
echo 'PASS: rooted conntrack persistence, no kernel calls; no-service and already-enabled live branches'

INIT_SYS=systemd
SBX_NO_SERVICE=1 setup_services
[[ ! -e "$UNIT_DIR" ]]
setup_services
setup_services update
rg -Fxq "ExecStart=$SB_BIN run -C $SB_DIR" "$UNIT_DIR/sing-box.service"
rg -Fxq "ExecStart=$CORE_BIN apply" "$UNIT_DIR/sbx-firewall.service"
rg -Fxq "ReadWritePaths=$APP_DIR $SB_DIR" "$UNIT_DIR/sbx-panel.service"
svc_do restart sing-box
if svc_do status sing-box; then exit 1; fi
INIT_SYS=openrc
setup_services
setup_services update
for name in sing-box sbx-panel sbx-firewall; do [[ -x "$INIT_DIR/$name" ]]; done
rg -Fxq "command=\"$SB_BIN\"" "$INIT_DIR/sing-box"
rg -Fxq "output_log=\"$ROOT/var/log/sing-box.log\"" "$INIT_DIR/sing-box"
rg -Fxq "error_log=\"$ROOT/var/log/sbx-panel.log\"" "$INIT_DIR/sbx-panel"
rg -Fxq "pidfile=\"$ROOT/run/\${RC_SVCNAME}.pid\"" "$INIT_DIR/sbx-panel"
svc_do stop sbx-panel
[[ ! -s "$calls" ]]
# Toggle only the dispatch condition; the unit/script destinations remain fixtures.
(
  ROOT=""
  UNIT_DIR="$tmp/live/units" INIT_DIR="$tmp/live/init"
  mkdir -p -- "$UNIT_DIR" "$INIT_DIR"
  INIT_SYS=systemd
  setup_services
  setup_services update
  INIT_SYS=openrc
  setup_services
  setup_services update
  rg -Fxq 'output_log="/var/log/sbx-panel.log"' "$INIT_DIR/sbx-panel"
  [[ $(<"$calls") == $'systemctl daemon-reload\nsystemctl enable sing-box sbx-firewall sbx-panel\nsystemctl daemon-reload\nrc-update add sbx-firewall default\nrc-update add sing-box default\nrc-update add sbx-panel default' ]]
)
: > "$calls"
echo 'PASS: isolated systemd/OpenRC paths and host registration semantics (mocked)'

seed_resolver() { printf '# systemd-resolved stub: 127.0.0.53\nnameserver 192.0.2.53\n' > "$1"; }
clean_resolver() { [[ $(<"$1") == 'nameserver 192.0.2.53' ]]; }
head_path="$ROOT/etc/resolvconf/resolv.conf.d/head"
mkdir -p -- "${head_path%/*}" "$ROOT/run"
seed_resolver "$head_path"
seed_resolver "$ROOT/run/resolv.conf"
ln -s ../run/resolv.conf "$ROOT/etc/resolv.conf"
fix_resolv_conf_misdetection
clean_resolver "$head_path"
clean_resolver "$ROOT/run/resolv.conf"
[[ -L "$ROOT/etc/resolv.conf" ]]
seed_resolver "$head_path"
seed_resolver "$ROOT/run/override-head"
seed_resolver "$ROOT/run/override-resolv"
SBX_RESOLVCONF_HEAD="$ROOT/run/override-head" SBX_RESOLV_CONF="$ROOT/run/override-resolv" fix_resolv_conf_misdetection
clean_resolver "$ROOT/run/override-head"
clean_resolver "$ROOT/run/override-resolv"
rg -Fq '127.0.0.53' "$head_path"
seed_resolver "$tmp/outside"
ln -s "$tmp/outside" "$ROOT/run/escape"
SBX_RESOLVCONF_HEAD="$tmp/outside" SBX_RESOLV_CONF="$ROOT/run/escape" fix_resolv_conf_misdetection
rg -Fq '127.0.0.53' "$tmp/outside"
[[ ! -s "$calls" ]]
(
  ROOT=""
  export SBX_RESOLVCONF_HEAD="$tmp/live/head" SBX_RESOLV_CONF="$tmp/live/resolv"
  seed_resolver "$SBX_RESOLVCONF_HEAD"
  seed_resolver "$SBX_RESOLV_CONF"
  resolved_active=1 fix_resolv_conf_misdetection
  rg -Fq '127.0.0.53' "$SBX_RESOLV_CONF"
  fix_resolv_conf_misdetection
  clean_resolver "$SBX_RESOLVCONF_HEAD"
  clean_resolver "$SBX_RESOLV_CONF"
  [[ $(<"$calls") == $'systemctl is-active --quiet systemd-resolved\nsystemctl is-active --quiet systemd-resolved\nresolvconf -u' ]]
)
: > "$calls"
echo 'PASS: default, override and symlink resolver paths; live active/inactive behavior (mocked)'

mkdir -p -- "$APP_DIR" "$SB_DIR" "$BIN_DIR"
touch -- "$APP_DIR/iptables.sh" "$CMD_PATH" "$SB_BIN" "$CORE_BIN" "$BIN_DIR/libcronet.so"
cleanup_legacy_backend
[[ ! -e "$APP_DIR/iptables.sh" ]]
# Calling either firewall helper or uninstall's backend must never reach a real binary.
(
  CORE_BIN=fake_core
  fw_apply
)
# Exercise both service layouts at once; uninstall must work even without an init manager.
printf 'fixture\n' > "$SB_DIR/config.json"
INIT_SYS=none
(
  upgrade_stop_consumers() { record 'upgrade_stop_consumers'; }
  fw_clear() { record 'fw_clear'; }
  uninstall_all <<< y
)
[[ ! -e "$APP_DIR" && ! -e "$SB_DIR" && ! -e "$CMD_PATH" && ! -e "$SB_BIN" && ! -e "$CORE_BIN" && ! -e "$BIN_DIR/libcronet.so" ]]
[[ ! -e "$CONNTRACK_SYSCTL_CONF" && ! -s "$calls" ]]
for name in sing-box sbx-panel sbx-firewall; do
  [[ ! -e "$UNIT_DIR/$name.service" && ! -e "$INIT_DIR/$name" ]]
done
archives=("$ROOT"/var/backups/sbx-sing-box-*.tar.gz)
[[ ${#archives[@]} == 1 && -f "${archives[0]}" ]]
tar -tzf "${archives[0]}" | rg -Fxq 'sing-box/config.json'
echo 'PASS: sandbox uninstall only touches staged files and preserves a config backup'
