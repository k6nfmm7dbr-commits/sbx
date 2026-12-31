#!/usr/bin/env bash
# Isolated contract tests: no network or live process/service discovery.
set -Eeuo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export SBX_ROOT="$tmp/root"
unset SBX_NO_SERVICE
rg -v '^main "\$@"$' "$repo/sbx.sh" > "$tmp/library"
# shellcheck source=/dev/null
source "$tmp/library"
init_colors
reject() { if "$@"; then echo "unexpected success: $1" >&2; exit 1; fi; }
curl() {
  case ${!#} in
    */readyz) printf '%s\n%s' "$body" "$code" ;;
    */healthz) printf '%s\n200' "$legacy" ;;
    *) return 1 ;;
  esac
}
legacy='{"ok":true,"sample_age_s":2}'
body=$'{\n "ready" : true, "collector_ok": false, "policy_ok" : true }\r\n'
code=200
collector=unknown
upgrade_probe local ''
[[ $collector == false ]]
for code in 201 302 401 503; do reject upgrade_probe local legacy; done
code=404
reject upgrade_probe local ''
upgrade_probe local legacy
for legacy in '{}' '{"ok":false}' '{"ok":true,"policy_ok":false}' 'html'; do
  reject upgrade_probe local legacy
done
legacy='{"ok":true}'
code=200
for body in '{"ready":true,"policy_ok":false}' '{"ready":true}' '{"policy_ok":true,"ready":"true"}' \
  '{"nested":{"ready":true,"policy_ok":true}}' '{"ready":true,"ready":false,"policy_ok":true}' \
  '{"policy_ok":true,"ready":true,}' '{"ready":true,"policy_ok":true}{}' '"ready":true,"policy_ok":true'; do
  reject upgrade_probe local legacy
done
echo 'PASS: strict typed probes, collector degradation and rollback-only 404 fallback'

UPGRADE_DIR=$tmp
ss() { return 1; }
upgrade_command() {
  case $1 in
    "$tmp/stage/sbx-core") printf '%s\n' "$mock_ports" ;;
    ss) printf '%s\n' "$mock_rows" ;;
    *) return 1 ;;
  esac
}
mock_ports=invalid
upgrade_check_node_ports  # sandbox must not even invoke stage/node or ss
sbx_host_runtime() { :; }
(
  INIT_SYS=openrc
  panel_get() { case $1 in listen) echo 127.0.0.1 ;; port) echo 9090 ;; esac; }
  svc_do() { [[ $2 == sing-box ]] || return "$panel_rc"; }
  sleep() { :; }
  panel_rc=0
  body='{"ready":true,"policy_ok":true}'
  upgrade_health 1 1
  body='{"ready":true,"policy_ok":false}'
  reject upgrade_health 1 1 legacy
  [[ $PROBE_FAILURE == readiness ]]
  panel_rc=124
  reject upgrade_health 1 0 legacy
  [[ $PROBE_FAILURE == panel-state ]]
  panel_rc=3
  upgrade_health 1 0 legacy
)
echo 'PASS: policy failures and unknown service states cannot confirm recovery'
reject upgrade_check_node_ports
upgrade_managed_pid() { echo 321; }
mock_ports=12345
mock_rows='tcp LISTEN 0 123 *:12345 *:* users:(("sing-box",pid=321,fd=7))'
upgrade_check_node_ports
for mock_rows in "${mock_rows/321/123}" 'tcp LISTEN 0 123 *:12345 *:*' \
  'tcp LISTEN users:(("sing-box",pid=321,fd=7),("other",pid=234,fd=9))'; do
  reject upgrade_check_node_ports
done
echo 'PASS: sandbox skips probes; ambiguous owner and spoofed names fail closed'

systemctl() { [[ $1 != "$fail" ]]; }
rc-update() { return 1; }
INIT_SYS=systemd
fail=daemon-reload
reject setup_services update
fail=enable
reject setup_services
mkdir -p "$tmp/bad/sing-box.service"
UNIT_DIR="$tmp/bad" reject setup_services update 2>/dev/null
INIT_SYS=openrc
reject setup_services
chmod() { return 1; }
reject setup_services update
echo 'PASS: service write, reload, enable and chmod failures propagate under conditionals'

# A failed chmod must not truncate or replace the active init script.
printf 'prior\n' > "$INIT_DIR/sing-box"
reject setup_services update
[[ $(<"$INIT_DIR/sing-box") == prior ]]
unset -f chmod
(
  mkdir -p "$APP_DIR/.install-pending" "$BIN_DIR"
  touch "$PANEL_CONF" "$SB_BIN" "$CORE_BIN"
  chmod 755 "$SB_BIN" "$CORE_BIN"
  sbx_host_runtime() { :; }
  core_version_of() { echo "$APP_VERSION"; }
  upgrade_inspect() { UPGRADE_STATE=none; }
  upgrade_recovery_blocked() { return 1; }
  upgrade_command() { :; }
  install_self() { :; }
  setup_services() { touch "$tmp/registered"; }
  start_all() { :; }
  fw_apply() { :; }
  upgrade_health() { [[ -f "$tmp/registered" ]]; }
  repair_install
  [[ ! -e "$APP_DIR/.install-pending" ]]
  if (repair_install) >/dev/null 2>&1; then exit 1; fi
)
echo 'PASS: failed unit writes preserve the old file; repair requires a pending install'

# Reject arbitrary redirect destinations. Only accept the official tag URL.
(
  unset SBX_RELEASE_TAG
  curl() { case ${!#} in https://api.github.com/*) return 22 ;; *) printf '%s' "$mock_redirect" ;; esac; }
  mock_redirect="https://github.com/$RELEASE_REPO/releases/tag/v$APP_VERSION"
  [[ $(resolve_release_tag) == "v$APP_VERSION" ]]
  mock_redirect="https://example.invalid/releases/tag/v$APP_VERSION"
  reject resolve_release_tag
  mock_redirect="https://github.com/$RELEASE_REPO/releases/tag/v0.0.1"
  reject resolve_release_tag
)

# A menu already waiting for input must hand off before running an old command.
(
  mkdir -p "$APP_DIR"
  cp "$tmp/library" "$SELF_PATH"
  upgrade_owned() { :; }
  banner() { :; }; core_node() { echo 0; }; sb_running() { :; }; panel_running() { :; }; panel_url() { :; }
  do_update() { touch "$tmp/stale"; }
  read() { printf 'APP_VERSION="9.9.9"\ntouch "%s/reloaded"\n' "$tmp" > "$SELF_PATH"; c=2; }
  main_menu >/dev/null
)
[[ -f $tmp/reloaded && ! -f $tmp/stale ]]
echo 'PASS: stale menu handed off to installed script'

(
  panel_get() { case $1 in listen) echo 0.0.0.0 ;; port) echo 9090 ;; esac; }
  curl() {
    case ${!#} in
      http://127.0.0.1:9090/readyz) printf '%s\n%s' "$body" "$code" ;;
      http://127.0.0.1:9090/healthz) printf '{"ok":true}\n200' ;;
      'http://127.0.0.1:9090/healthz?detail=1') printf '%s\n200' "$detail" ;;
      *) return 1 ;;
    esac
  }
  body='{"ready":true,"policy_ok":true}' code=200
  detail='{"ok":true,"sample_age_s":17,"dns_stale":2,"dns_unresolved":4}'
  doctor_probe > "$tmp/report"
  rg -q 'sample_age_s=17.*dns_stale=2.*dns_unresolved=4' "$tmp/report"
  code=503
  reject doctor_probe
  code=404 detail='{"ok":true}'
  doctor_probe > "$tmp/report"
  rg -q 'sample_age_s=unknown' "$tmp/report"
  detail='{"ok":true,"dns_stale":false}'
  reject doctor_probe
)
echo 'PASS: doctor checks readiness, typed details and legacy responses'

(
  db="$tmp/large database"
  truncate -s 2147483648 "$db"
  truncate -s 2097152 "$db-wal"
  [[ $(database_kib "$db") == 2099200 ]]
  timeout() { [[ $* == '-k 5 1655 candidate db-check' ]] && touch "$tmp/checked"; return 124; }
  reject database_check candidate "$db"
  [[ -f $tmp/checked ]]
  : > "$db"
  reject database_kib "$db"
)
echo 'PASS: WAL-inclusive large DB budget, timeouts fail closed'

(
  mkdir -p "$APP_DIR" "$SB_DIR" "$BIN_DIR"
  touch "$PANEL_CONF"
  truncate -s 10485760 "$APP_DIR/traffic.db"
  truncate -s 1048576 "$APP_DIR/traffic.db-wal"
  panel_get() { case $1 in db) echo "$APP_DIR/traffic.db" ;; *) echo "$APP_DIR/$1" ;; esac; }
  upgrade_inspect() { UPGRADE_STATE=none; }
  upgrade_recovery_blocked() { return 1; }
  check_space() { [[ $2 == $((32768+11264+48)) ]]; }
  du() {
    [[ $* == "-sk -- ${PANEL_CONF#/} ${SB_DIR#/}" ]] || return 1
    printf '16 panel\n32 config\n'
  }
  printf '#!/usr/bin/env bash\n[[ $1 == db-backup ]] && touch "$2"\n' > "$CORE_BIN"
  chmod 755 "$CORE_BIN"
  sbx_backup
  [[ -s $(echo "$ROOT"/var/backups/sbx-*/SHA256SUMS) ]]
)
echo 'PASS: backup counts archived files and database with WAL exactly once'

(
  cp "$tmp/library" "$SELF_PATH"
  db_path="$APP_DIR/traffic.db"
  panel_get() { [[ $1 == db ]] && echo "$db_path"; }
  core_version_of() { echo "$APP_VERSION"; }
  upgrade_inspect() { UPGRADE_STATE=none; }
  upgrade_recovery_blocked() { return 1; }
  upgrade_command() { :; }
  database_check() { [[ $1 == "$CORE_BIN" && $2 == "$db_path" ]]; }
  sbx_host_runtime() { return 1; }
  df() { printf 'disk 123 45 1048576 3%% /\n'; }
  SBX_RELEASE_TAG=v3.0.100
  sbx_doctor > "$tmp/report"
  rg -q '可升级至 Release：v3.0.100' "$tmp/report"
  rg -q '11264 KiB' "$tmp/report"
  rg -q '可用 1024 MiB' "$tmp/report"
  SBX_RELEASE_TAG=v3.0.1
  reject sbx_doctor > "$tmp/report" 2>&1
  rg -q '低于本机' "$tmp/report"
)
echo 'PASS: doctor reports free disk, DB footprint and release ordering'
