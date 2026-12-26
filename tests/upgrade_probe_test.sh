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
