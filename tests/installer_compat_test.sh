#!/usr/bin/env bash
# Mock-only installer checks; never change installed files, services or packages.
set -Eeuo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export SBX_ROOT="$tmp/root" SBX_LOCK="$tmp/node.lock"
rg -v '^main "\$@"$' "$repo/sbx.sh" > "$tmp/library.sh"
# shellcheck source=/dev/null
source "$tmp/library.sh"
init_colors

# Expect only verified status; do not let the harness silently swallow a failure.
expect() {
  local expected="$1" rc=0
  shift
  "$@" || rc=$?
  if [[ "$rc" != "$expected" ]]; then printf 'expected rc=%s, got %s: %s\n' "$expected" "$rc" "$*" >&2; exit 1; fi
}
for v in 1.14.3+build v1.14.3 v01.014.003 1.15.0-rc.1+build; do expect 0 sb_version_ge "$v" 1.14.3; done
for v in 1.14.3-rc.1+build 1.14 1.x.3 999999999999999999999.1.1 1.14.3.4 '1.14.3+'; do expect 1 sb_version_ge "$v" 1.14.3; done
expect 1 sb_version_ge 1.14.3 invalid
expect 0 sb_supports_snell 'sing-box version v1.14.0-rc.1+build'
expect 1 sb_supports_snell 'sing-box version invalid'
printf 'PASS: versions and Snell threshold\n'

# Independent processes/FDs, but a temporary lock only.
exec 8>>"$SBX_LOCK"
flock -n 8
expect 75 sbx_lock false
flock -u 8
expect 0 sbx_lock true
exec 8>&-
printf 'PASS: immediate concurrent-lock error 75\n'

# Hide socket tools only from this function so the backend path is exercised.
command() { if [[ "$1" == -v && ( "$2" == ss || "$2" == netstat ) ]]; then return 1; fi; builtin command "$@"; }
CORE_BIN="$tmp/core"
expect 2 port_busy 10443
expect 1 pick_port
CORE_BIN=$(command -v bash)
core_node() { return "$FAKE_RC"; }
FAKE_RC=127 expect 2 port_busy 10443
FAKE_RC=1 expect 1 port_busy 10443
FAKE_RC=0 expect 0 port_busy 10443
unset -f command
printf 'PASS: occupied/free/unknown port results\n'

# The live-path checks below replace the package, service and network commands with mocks.
sbx_host_runtime() { :; }
# Package preflight tests use functions, not the host package manager or nft.
(
  PKG=apt
  unset SBX_NO_SERVICE
  command() { if [[ "$1 $2" == '-v nft' ]]; then [[ -e "$tmp/installed-nft" ]]; else builtin command "$@"; fi; }
  apt-get() { printf 'apt:%s\n' "$*" >> "$tmp/preflight"; [[ "$*" != 'update -qq' || "${FAIL_INDEX:-0}" != 1 ]]; }
  pkg_install() { [[ "$*" == nftables ]] || return 1; printf 'install:%s\n' "$*" >> "$tmp/preflight"; touch "$tmp/installed-nft"; }
  nft() { [[ "$*" == 'list tables' ]] || return 1; printf 'kernel:%s\n' "$*" >> "$tmp/preflight"; }
  : > "$tmp/preflight"
  FAIL_INDEX=1
  if ( upgrade_preflight ); then exit 1; fi
  [[ $(<"$tmp/preflight") == $'apt:--simulate check\napt:update -qq' ]]
  [[ ! -e "$tmp/installed-nft" ]]
  : > "$tmp/preflight"
  FAIL_INDEX=0
  upgrade_preflight
  [[ $(<"$tmp/preflight") == $'apt:--simulate check\napt:update -qq\ninstall:nftables\nkernel:list tables' ]]
  : > "$tmp/preflight"
  upgrade_preflight
  [[ $(<"$tmp/preflight") == $'apt:--simulate check\nkernel:list tables' ]]
)
printf 'PASS: missing nftables preflight, index failure, repeat-call idempotence\n'

# Run real dependency dispatch against in-process APT and command fixtures.
(
  PKG=apt
  declare -A missing=([openssl]=1)
  command() { [[ "$1" == -v && ${missing[$2]:-0} == 0 ]]; }
  ensure_conntrack_acct() { :; }
  nft() { [[ "$*" == 'list tables' ]]; }
  apt-get() {
    printf '%s\n' "$*" >> "$tmp/deps.calls"
    case "$*" in
      'update -qq') return 0 ;;
      'install -y openssl') [[ "$DEBIAN_FRONTEND" == noninteractive ]]; missing[openssl]=0 ;;
      'install -y jq') printf 'mock apt failure\n' >&2; return 100 ;;
      *) return 98 ;;
    esac
  }
  install_deps > "$tmp/deps.out" 2>&1
  [[ ! -e "$tmp/deps.calls" ]]
  missing[sha256sum]=1 missing[jq]=1
  install_deps > "$tmp/deps.out" 2>&1
  [[ $(<"$tmp/deps.calls") == $'update -qq\ninstall -y openssl\ninstall -y jq' ]]
  rg -Fq 'apt-get install -y jq' "$tmp/deps.out"
  rg -Fq 'mock apt failure' "$tmp/deps.out"
)
printf 'PASS: lazy APT index, independent checksum fallback, one install attempt\n'

(
  BIN_DIR="$tmp/kernel-bin" SB_BIN="$tmp/kernel-bin/sing-box"
  OS_FAMILY=alpine GH_PROXY='' SB_VERSION_PIN=999.0.0
  kernel_urls="$tmp/kernel.urls"
  sb_arch() { echo amd64; }
  curl() { printf '%s\n' "${@: -1}" >> "$kernel_urls"; return 22; }
  expect 1 install_sing_box force
  [[ ! -e "$kernel_urls" && ! -e "$BIN_DIR" ]]
  sb_expected_sha() { if [[ "$1" == *-musl.tar.gz ]]; then printf '%064d\n' 1; fi; }
  expect 1 install_sing_box force
  [[ $(<"$kernel_urls") == 'https://github.com/SagerNet/sing-box/releases/download/v999.0.0/sing-box-999.0.0-linux-amd64-musl.tar.gz' ]]
  [[ ! -e "$BIN_DIR/.sing-box-transaction" ]]
)
printf 'PASS: kernel preflights primary and fallback before fetching each\n'

(
  BIN_DIR="$tmp/core-bin" CORE_BIN="$tmp/core-bin/sbx-core"
  SBX_CORE_BIN="$tmp/local-core"
  printf '#!/bin/sh\necho fixture-core\n' > "$SBX_CORE_BIN"
  chmod 0755 "$SBX_CORE_BIN"
  trap 'touch "$tmp/caller-exit"' EXIT
  install_sbx_core
  [[ $("$CORE_BIN" version) == fixture-core && ! -e "$tmp/caller-exit" ]]
  if compgen -G "$BIN_DIR/.sbx-core.*" || declare -F cleanup; then exit 1; fi
  unset SBX_CORE_BIN
  DIST_SHA=$(printf '%040d' 1) DIST_BASE=https://release.invalid
  curl() { return 22; }
  expect 1 install_sbx_core
  [[ $("$CORE_BIN" version) == fixture-core && ! -e "$tmp/caller-exit" ]]
  if compgen -G "$BIN_DIR/.sbx-core.*"; then exit 1; fi
)
[[ -f "$tmp/caller-exit" ]]
printf 'PASS: local core publication and manifest failure both clean up without changing the caller trap\n'

core_node() {
  case "$1" in
    last) echo 11 ;;
    get-host) echo 192.0.2.1 ;;
    get-host6) echo 2001:db8::1 ;;
    links) printf '%s\n' "$*" ;;
    ss2022-key) echo fixture-key ;;
    list) : ;;
    *) return 1 ;;
  esac
}
show_links_for_last > "$tmp/links"
rg -Fxq 'links 11 --host 192.0.2.1 --host6 2001:db8::1' "$tmp/links"
prompt_ss2022_method() { echo 2022-blake3-aes-128-gcm; }
pick_port() { echo 10443; }
prompt_port() { echo 10443; }
prompt_name() { echo fixture; }
commit_node() { return "$COMMIT_RC"; }
# Run at top level under errexit, so the warning and next command are reachable.
do_add_ss() { commit_node; }
COMMIT_RC=2 add_ss > "$tmp/rc2" 2>&1
rg -Fq '流量统计规则应用失败' "$tmp/rc2"
COMMIT_RC=1 add_ss > "$tmp/rc1" 2>&1
rg -Fq '节点添加失败' "$tmp/rc1"
exec 8>>"$SBX_LOCK"
flock -n 8
menu_remove_node > "$tmp/delete" 2>&1 <<< $'11\ny'
rg -Fq '删除失败' "$tmp/delete"
if rg -Fq '要一并清除吗' "$tmp/delete"; then exit 1; fi
flock -u 8
exec 8>&-
printf 'PASS: IPv6 share address, commit statuses 1/2, no history cleanup on lock conflict\n'

# Public probes reject malformed addresses and keep bounded transport timeouts.
curl() {
  [[ "$*" == *'--connect-timeout 2 -m 3 '* ]] || return 1
  case "${@: -1}" in
    https://api.ipify.org) printf '999.999.999.999\n' ;;
    https://ipv4.icanhazip.com) printf '192.0. 2.1\n' ;;
    https://ifconfig.me/ip) printf '203.0.113.5\n'; return 22 ;;
    https://4.ipw.cn) printf '192.0.2.7\r\n' ;;
    https://api6.ipify.org) printf 'fe90::1\n' ;;
    https://ipv6.icanhazip.com) printf '::::\n' ;;
    https://6.ipw.cn) printf '2001:db8::7\n' ;;
    *) return 1 ;;
  esac
}
(ROOT=""; [[ $(public_ip) == 192.0.2.7 && $(public_ip6) == 2001:db8::7 ]])
expect 0 sbx_valid_sni 'one.two-example.test'
for name in 'a..example.test' '-a.example.test' 'a-.example.test' 'a.example-.test'; do
  expect 1 sbx_valid_sni "$name"
done

fake_panel_port=9234 writes=0 restarts=0 fail_new=0
panel_get() { [[ "$1" == port ]] && printf '%s\n' "$fake_panel_port"; }
panel_set() { [[ "$1" == port ]] || return 1; fake_panel_port=$2; writes=$((writes+1)); }
port_busy() { return "$BUSY"; }
svc_do() { [[ "$*" == 'restart sbx-panel' ]] || return 1; restarts=$((restarts+1)); [[ "$fail_new" != 1 || "$fake_panel_port" == 9234 ]]; }
wait_service_active() { [[ "$*" == 'sbx-panel 3' ]]; }
BUSY=0 expect 0 sbx_change_panel_port 0009234
BUSY=0 expect 1 sbx_change_panel_port 9345
BUSY=2 expect 1 sbx_change_panel_port 9345
[[ "$writes/$restarts/$fake_panel_port" == 0/0/9234 ]]
fail_new=1 BUSY=1 expect 1 sbx_change_panel_port 9345
[[ "$writes/$restarts/$fake_panel_port" == 2/2/9234 ]]
fail_new=0 BUSY=1 expect 0 sbx_change_panel_port 9345
[[ "$writes/$restarts/$fake_panel_port" == 3/3/9345 ]]
printf 'PASS: bounded public probes, strict SNI, panel port preflight and restart rollback\n'

(
  unset SBX_INSTALL_PORT SBX_INSTALL_LISTEN SBX_NONINTERACTIVE
  SBX_NONINTERACTIVE=1 SBX_INSTALL_PORT=18080 SBX_INSTALL_LISTEN=::1 expect 0 validate_env
  SBX_NONINTERACTIVE=true expect 1 validate_env
  SBX_INSTALL_PORT=65536 expect 1 validate_env
  SBX_INSTALL_LISTEN='[::1]:18080' expect 1 validate_env
  SB_VERSION_PIN=1.14.3
  expect 1 sb_kernel_needs_change v1.14.3+build
  expect 0 sb_kernel_needs_change 1.14.3-rc.1
  expect 0 sb_kernel_needs_change 1.15.0
  SB_VERSION_PIN=''
  expect 1 sb_kernel_needs_change 1.15.0
  expect 0 sb_kernel_needs_change 1.14.2
  expect 0 sb_kernel_needs_change 1.14.3
  expect 1 sb_kernel_needs_change "$SB_VERSION_DEFAULT"
)
printf 'PASS: unattended option validation and exact kernel pin\n'
