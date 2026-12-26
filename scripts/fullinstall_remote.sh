#!/usr/bin/env bash
# Destructive: run only in the disposable NoCloud guest.
set -Eeuo pipefail
umask 077
init=$1 prior=$2 candidate=$3
[[ ${SBX_DISPOSABLE_VM:-} == 1 && $EUID == 0 && $(uname -m) == x86_64 ]]
[[ $PWD == /run/fixture && -c /dev/ttyS1 ]]
grep -q ' /run/fixture iso9660 ro,' /proc/mounts
case $init in
  systemd) [[ $(cat /proc/1/comm) == systemd && -f /etc/debian_version ]] ;;
  openrc) [[ -f /etc/alpine-release && $(rc-status -r) == default ]] ;;
  *) exit 1 ;;
esac
for path in /etc/{sbx,sing-box} /usr/local/bin/{sbx,sbx-core,sing-box}; do
  [[ ! -e $path && ! -L $path ]]
done
unset SBX_DISPOSABLE_VM
work=$(mktemp -d /var/tmp/gate.XXXXXXXX)
trap 'echo "GATE: failure at line $LINENO" >&2' ERR
# No host trust changes. Both revisions use their original installer and URL logic.
openssl req -x509 -nodes -newkey rsa:2048 -days 1 -subj /CN=github.com \
  -addext 'subjectAltName=DNS:github.com,DNS:raw.githubusercontent.com' \
  -keyout "$work/key" -out "$work/cert" >/dev/null 2>&1
printf '\n127.0.0.1 github.com raw.githubusercontent.com\n' >>/etc/hosts
cat /etc/ssl/certs/ca-certificates.crt "$work/cert" > "$work/ca"
export CURL_CA_BUNDLE="$work/ca" NO_COLOR=1
python3 - "$work" <<'PY' >"$work/http.log" 2>&1 &
import http.server as http, ssl, sys, os
base = sys.argv[1]
os.chdir('web')
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(base+'/cert', base+'/key')
with http.ThreadingHTTPServer(('127.0.0.1',443), http.SimpleHTTPRequestHandler) as server:
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
PY
server=$!
trap 'kill "$server" 2>/dev/null || :; rm -rf "$work"' EXIT
repo=k6nfmm7dbr-commits/sbx
raw=https://raw.githubusercontent.com/$repo
conf=/etc/sbx/panel.json
core=/usr/local/bin/sbx-core
panel=http://127.0.0.1:18080
hash() { sha256sum "web/$repo/$1/sbx.sh" | cut -d' ' -f1; }
fresh() {
  local rev=$1
  curl -qfsS --retry 10 --retry-connrefused --retry-delay 1 "$raw/$rev/sbx.sh" -o "$work/setup"
  cmp "$work/setup" "web/$repo/$rev/sbx.sh"
  SBX_NONINTERACTIVE=1 SBX_INSTALL_LISTEN=127.0.0.1 SBX_INSTALL_PORT=18080 \
    SBX_DIST_SHA="$rev" SBX_SCRIPT_SHA256="$(hash "$rev")" bash "$work/setup" >"$work/install" 2>&1
  jq -e '.port == 18080 and .listen == "127.0.0.1" and (.token|length)>0' "$conf" >/dev/null
  [[ $(stat -c %a "$conf") == 600 ]]
  if grep -Fq "$(jq -r .token "$conf")" "$work/install"; then exit 1; fi
}
update() {
  if ! SBX_DIST_SHA="$candidate" SBX_UPDATE_SHA256="$(hash "$candidate")" sbx --update "$@" >"$work/update" 2>&1; then
    {
      sed 's/^/log: /' "$work/update"
      echo "-- readyz:"
      curl -q -sS --max-time 3 -i "$panel/readyz" || true
      echo
      echo "-- etc/sbx:"
      ls -la /etc/sbx || true
      echo "-- panel log:"
      if [[ $init == systemd ]]; then
        journalctl -u sbx-panel -n 40 --no-pager 2>/dev/null || true
      else
        tail -n 40 /var/log/messages 2>/dev/null || true
      fi
    } 2>&1 | sed 's/^/GATE: update| /' >&2 || true
    return 1
  fi
}
check() {
  local dir=web/$repo/$1 service streak=0 i
  cmp -s "$dir/sbx.sh" /etc/sbx/sbx.sh
  cmp -s "$dir/sbx-core-linux-amd64" "$core"
  [[ $(sing-box version | awk 'NR==1 {print $3}') == 1.14.9 ]]
  if [[ -e /etc/sbx/.upgrade-transaction || -e /etc/sbx/.upgrade-transaction-discard ]]; then
    echo 'GATE: upgrade transaction remains' >&2
    { ls -laR /etc/sbx/.upgrade-transaction /etc/sbx/.upgrade-transaction-discard
      echo '--- phase:'; cat /etc/sbx/.upgrade-transaction/phase /etc/sbx/.upgrade-transaction-discard/phase
    } 2>&1 | sed 's/^/GATE: tx| /' >&2 || true
    sed 's/^/GATE: update| /' "$work/update" >&2 || true
    return 1
  fi
  for ((i=0;i<60;i++)); do
    if curl -qfs --max-time 2 "$panel/readyz" | jq -e '.ready and .policy_ok and .collector_ok' >/dev/null; then
      streak=$((streak+1))
      if (( streak == 3 )); then break; fi
    else streak=0; fi
    sleep 1
  done
  [[ $streak == 3 ]]
  for service in sbx-panel sbx-firewall sing-box; do
    if [[ $init == systemd ]]; then
      systemctl is-active --quiet "$service"
      systemctl is-enabled --quiet "$service"
    else
      rc-service "$service" status >/dev/null
      [[ -L /etc/runlevels/default/$service ]]
    fi
  done
  nft -j list counters table inet sbx_traffic | jq -e 'any(.nftables[]; .counter.name == "sbx_sys_i")' >/dev/null
}
remove_install() {
  sbx --uninstall >"$work/remove" 2>&1 <<<'y'
  local path
  for path in /etc/{sbx,sing-box} /usr/local/bin/{sbx,sbx-core,sing-box,libcronet.so} \
    /etc/init.d/{sbx-panel,sbx-firewall,sing-box} /etc/systemd/system/{sbx-panel,sbx-firewall,sing-box}.service; do
    [[ ! -e $path && ! -L $path ]]
  done
  nft -j list tables | jq -e 'all(.nftables[] | .table? // empty; (.name | startswith("sbx_")) | not)' >/dev/null
}
echo 'GATE: install pinned release and create persistent state'
fresh "$prior"
check "$prior"
jq -er '"Authorization: Bearer " + .token' "$conf" > "$work/auth"
curl -qfsS --max-time 90 -H "@$work/auth" -H 'Content-Type: application/json' \
  -d '{"type":"shadowsocks","name":"gate-test","method":"2022-blake3-aes-128-gcm","port":28388}' \
  "$panel/api/nodes" | jq -e '.node.name == "gate-test" and .node.port == 28388' >/dev/null
db=$(jq -er .db "$conf")
sqlite3 -cmd '.timeout 5000' "$db" "INSERT INTO daily(day,scope,rx,tx) VALUES(date('now','-1 day'),'gate-test',42,63);"
state() {
  jq -cS '[.token,.listen,.port,.nodes_file,.db]' "$conf"
  jq -cS . "$(jq -er .nodes_file "$conf")"
  sqlite3 -cmd '.timeout 5000' "$db" "SELECT rx,tx FROM daily WHERE scope='gate-test' AND rx=42 AND tx=63;"
}
state > "$work/state"
grep -Fxq '42|63' "$work/state"
sha256sum /usr/local/bin/{sbx,sing-box} > "$work/before"
check "$prior"

echo 'GATE: fail exactly one real service start and prove rollback'
cat >/run/reject-once <<'SH'
if [ -e /etc/sbx/.armed ]; then
  mv /etc/sbx/.armed /etc/sbx/.observed || exit 2
  exit 1
fi
SH
if [[ $init == systemd ]]; then
  hook=/etc/systemd/system/sbx-panel.service.d/gate.conf
  mkdir -p "${hook%/*}"
  printf '[Service]\nRestart=no\nExecStartPre=/bin/sh /run/reject-once\n' > "$hook"
  systemctl daemon-reload
else
  hook=/etc/conf.d/sbx-panel
  [[ ! -e $hook ]]
  echo 'start_pre() { /bin/sh /run/reject-once; }' > "$hook"
fi
touch /etc/sbx/.armed
if update --force; then echo 'GATE: unexpected success'; exit 1; fi
[[ -f /etc/sbx/.observed ]]
check "$prior"
sha256sum -c "$work/before"
state | cmp -s - "$work/state"
rm "$hook" /run/reject-once /etc/sbx/.observed
if [[ $init == systemd ]]; then systemctl daemon-reload; fi

echo 'GATE: force real replacement even for same-version builds, then repeat normally'
update --force
check "$candidate"
state | cmp -s - "$work/state"
update
check "$candidate"
state | cmp -s - "$work/state"
remove_install
echo 'GATE: fresh candidate and uninstall'
fresh "$candidate"
check "$candidate"
[[ $("$core" node count) == 0 ]]
sbx --version >/dev/null
remove_install
echo 'GATE: acceptance complete'
