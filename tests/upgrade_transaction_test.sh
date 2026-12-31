#!/usr/bin/env bash
# Black-box shell upgrade regressions, without network, root, services or nftables.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export MOCK_TMP="$tmp" MOCK_PIN=v3.0.40
export SBX_ROOT="$tmp/root" SBX_LOCK="$tmp/node.lock" MOCK_FAIL=none
unset SBX_SCRIPT_SHA256 SBX_UPDATE_SHA256 SBX_RELEASE_TAG SBX_RAW_BASE SBX_GH_PROXY SBX_SB_VERSION SBX_CORE_BIN SBX_SB_BIN SBX_NO_SERVICE
export PATH="$tmp/bin:$PATH"
mkdir "$tmp/bin" "$tmp/artifacts"
# Bypass root and pin platform detection to Debian/OpenRC so every external
# package, firewall and service call below can be checked by a strict mock.
sed -e 's/^require_root().*/require_root() { :; }/' \
    -e 's/sample<60/sample<3/' \
    -e '/^main "\$@"$/i detect_platform() { OS_FAMILY=debian; PKG=apt; INIT_SYS=openrc; }; sbx_host_runtime() { :; }' \
    "$repo/sbx.sh" > "$tmp/invoker"
cp "$tmp/invoker" "$tmp/artifacts/sbx.sh"
printf '\n# release candidate\n' >> "$tmp/artifacts/sbx.sh"
cp "$tmp/artifacts/sbx.sh" "$tmp/candidate"
cat > "$tmp/bin/curl" <<'MOCK'
#!/usr/bin/env bash
set -eu
args=("$@")
url=${args[${#args[@]}-1]}
printf 'curl %s\n' "$url" >> "$MOCK_TMP/calls"
if [[ "$url" == http://127.0.0.1:9090/healthz || "$url" == http://127.0.0.1:9090/readyz ]]; then
  if [[ "$MOCK_FAIL" == health-all || ( "$MOCK_FAIL" == health && -e "$MOCK_TMP/new-core" ) ]]; then exit 22; fi
  [[ -e "$MOCK_TMP/sbx-panel" ]] || exit 22
  if [[ "$url" == */readyz ]]; then
    [[ -e "$MOCK_TMP/new-core" ]] || { printf 'missing\n404'; exit 0; }
    if [[ $MOCK_FAIL == policy ]]; then printf '{"ready":true,"policy_ok":false}\n200'; exit 0; fi
    printf '%s\n' '{"collector_ok":true,"policy_ok":true,"ready":true}'
  else
    printf '%s\n' '{"ok":true}'
  fi
  printf 200
  exit 0
fi
case "$url" in
  https://api.github.com/repos/k6nfmm7dbr-commits/sbx/releases/latest)
    [[ $MOCK_FAIL != lookup ]] || exit 22
    echo '{"tag_name":"v3.0.40"}'; exit 0 ;;
  https://github.com/k6nfmm7dbr-commits/sbx/releases/download/v3.0.40/*|https://mirror.invalid/bin/sbx-core-linux-amd64)
    for ((i=0; i<${#args[@]}; i++)); do
      if [[ ${args[i]} == -o ]]; then cp -- "$MOCK_TMP/artifacts/${url##*/}" "${args[i+1]}"; exit; fi
    done ;;
esac
exit 98
MOCK
cat > "$tmp/bin/rc-service" <<'MOCK'
#!/usr/bin/env bash
set -eu
printf 'service %s %s\n' "$1" "$2" >> "$MOCK_TMP/calls"
case "$2" in
  status) [[ -e "$MOCK_TMP/$1" ]];;
  start|restart)
    if [[ "$1" == sbx-panel && "$MOCK_FAIL" == start && -e "$MOCK_TMP/new-core" ]]; then exit 1; fi
    if [[ "$1:$2" == sing-box:restart && -e "$MOCK_TMP/kernel-test" ]]; then
      current=old
      if rg -q '^kernel=new$' "$SBX_ROOT/usr/local/bin/sing-box"; then current=new; fi
      printf 'restart kernel %s\n' "$current" >> "$MOCK_TMP/calls"
      if [[ "$MOCK_FAIL" == rollback-restart || ( "$current" == new && "$MOCK_FAIL" == restart ) ]]; then
        rm -f "$MOCK_TMP/$1"; exit 1
      elif [[ "$current" == new && "$MOCK_FAIL" == status ]]; then
        rm -f "$MOCK_TMP/$1"; exit 0
      fi
    fi
    touch "$MOCK_TMP/$1" ;;
  stop) rm -f "$MOCK_TMP/$1" ;;
  *) exit 98 ;;
esac
MOCK
cat > "$tmp/bin/nft" <<'MOCK'
#!/usr/bin/env bash
printf 'nft %s\n' "$*" >> "$MOCK_TMP/calls"
[[ "$*" == 'list tables' && "$MOCK_FAIL" != nft ]]
MOCK
cat > "$tmp/bin/apt-get" <<'MOCK'
#!/usr/bin/env bash
printf 'apt %s\n' "$*" >> "$MOCK_TMP/calls"
[[ "$*" == '--simulate check' && "$MOCK_FAIL" != apt ]]
MOCK
MOCK_REAL_MV=$(command -v mv)
export MOCK_REAL_MV
cat > "$tmp/bin/mv" <<'MOCK'
#!/usr/bin/env bash
src=${@: -2:1} dest=${@: -1}
if [[ "$MOCK_FAIL" == wrapper && "$src" == */.sbx-wrapper.* ]]; then
  if cmp "$SBX_ROOT/etc/sbx/sbx.sh" "$MOCK_TMP/candidate"; then
    echo 'wrapper rename after self update' >> "$MOCK_TMP/calls"
  fi
  exit 1
fi
if [[ "$MOCK_FAIL" == restore && "$src" == */.sbx-restore.*/item && "$dest" == */sing-box ]]; then
  exit 1
fi
exec "$MOCK_REAL_MV" "$@"
MOCK
cat > "$tmp/bin/uname" <<'MOCK'
#!/usr/bin/env bash
[[ "$*" == '-m' ]] && echo x86_64
MOCK
cat > "$tmp/bin/rc-update" <<'MOCK'
#!/usr/bin/env bash
printf 'unexpected rc-update %s\n' "$*" >> "$MOCK_TMP/calls"
exit 98
MOCK
cat > "$tmp/bin/ss" <<'MOCK'
#!/usr/bin/env bash
echo ss >> "$MOCK_TMP/calls"
exit 1
MOCK
cat > "$tmp/bin/sleep" <<'MOCK'
#!/usr/bin/env bash
:
MOCK
chmod +x "$tmp/bin/"*
cat > "$tmp/bin/sync" <<'MOCK'
#!/usr/bin/env bash
# The transaction is mocked; real filesystem flushes are covered by the VM smoke.
[[ $# == 2 && "$1" == -f && ( "$2" == "$SBX_ROOT" || "$2" == "$SBX_ROOT/"* ) && -e "$2" ]]
MOCK
chmod +x "$tmp/bin/sync"
cat > "$tmp/new-core" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
# Fixture identity (old/new differs only in this line).
new=1
if [[ "$1" == version ]]; then
  echo 'sbx-core v3.0.40'
  exit 0
fi
printf 'core %s %s\n' "$new" "$*" >> "$MOCK_TMP/calls"
case "$1:$*" in
  'config-get:config-get listen') echo 0.0.0.0 ;;
  'config-get:config-get port') echo 9090 ;;
  'config-get:config-get nodes_file') echo "$SBX_DIR/custom-nodes.json" ;;
  'config-get:config-get nft_conf') echo "$SBX_DIR/custom-nft.conf" ;;
  'config-get:config-get db') echo "$SBX_DIR/traffic.db" ;;
  db-check:*) [[ $MOCK_FAIL != database ]] ;;
  config-migrate:*)
    [[ "$new" == 1 ]]
    touch "$MOCK_TMP/new-core"
    printf migrated > "$SBX_SB_CONF"
    printf migrated > "$SBX_DIR/panel.json"
    [[ "$MOCK_FAIL" != migrate ]] ;;
  'node:node ports')
    case $MOCK_FAIL in
      ports) echo sensitive-stderr >&2; exit 7 ;;
      ss) echo 12345 ;;
    esac ;;
  'node:node rulesets') echo new-cache > "${SBX_SB_CONF%/*}/rulesets/cache" ;;
  'node:node sync')
    [[ ${SBX_LOCK_HELD:-} == 1 && -e /proc/$$/fd/9 ]]
    printf '%s\n' '{"inbounds":[]}' > "$SBX_SB_CONF.candidate"
    printf new-nodes > "$SBX_DIR/custom-nodes.json.candidate" ;;
  'node:node commit')
    [[ ${SBX_LOCK_HELD:-} == 1 && -e /proc/$$/fd/9 ]]
    if [[ "$MOCK_FAIL" == marker ]]; then
      printf recovery > "$SBX_DIR/access-transition.nft"
      exit 1
    fi
    mv "$SBX_SB_CONF.candidate" "$SBX_SB_CONF"
    mv "$SBX_DIR/custom-nodes.json.candidate" "$SBX_DIR/custom-nodes.json"
    rc-service sing-box restart ;;
  apply:*)
    if [[ "$new" == 1 ]]; then
      printf new-nft > "$SBX_DIR/custom-nft.conf"
      printf new-policy > "$SBX_DIR/policy.nft"
    else
      rm -f "$MOCK_TMP/new-core"
    fi ;;
  *) exit 98 ;;
esac
MOCK
mv "$tmp/new-core" "$tmp/artifacts/sbx-core-linux-amd64"
sed 's/^new=1$/new=0/' "$tmp/artifacts/sbx-core-linux-amd64" > "$tmp/old-core"
reset() {
  rm -rf -- "$SBX_ROOT" "$tmp/new-core" "$tmp/sing-box" "$tmp/sbx-panel"
  : > "$tmp/calls"
  mkdir -p "$SBX_ROOT/etc/sbx" "$SBX_ROOT/etc/sing-box/rulesets" "$SBX_ROOT/etc/init.d" "$SBX_ROOT/usr/local/bin"
  app="$SBX_ROOT/etc/sbx"; sb="$SBX_ROOT/etc/sing-box"; bin="$SBX_ROOT/usr/local/bin"; init="$SBX_ROOT/etc/init.d"
  cp "$tmp/invoker" "$app/sbx.sh"
  printf old-wrapper > "$bin/sbx"
  cp "$tmp/old-core" "$bin/sbx-core"
  printf '#!/usr/bin/env bash\nif [[ $1 == check && $MOCK_FAIL == kernel ]]; then exit 2; fi\necho sing-box version 1.14.9\n' > "$bin/sing-box"
  chmod 755 "$bin/sbx-core" "$bin/sing-box"
  printf old-panel > "$app/panel.json"
  printf old-nodes > "$app/custom-nodes.json"
  chmod 600 "$app/custom-nodes.json"
  printf old-config > "$sb/config.json"
  printf old-cache > "$sb/rulesets/cache"
  printf old-nft > "$app/custom-nft.conf"
  printf old-policy > "$app/policy.nft"
  printf old-db > "$app/traffic.db"
  printf old-sing-box-unit > "$init/sing-box"
  printf old-firewall-unit > "$init/sbx-firewall"
  # The panel init script did not exist. Rollback must undo its creation.
  touch "$tmp/sing-box" "$tmp/sbx-panel"
  cp "$tmp/candidate" "$tmp/artifacts/sbx.sh"
  (cd "$tmp/artifacts"; sha256sum sbx.sh > sbx.sh.sha256; sha256sum sbx-core-linux-amd64 > SHA256SUMS)
}
report_fail() { cat "$tmp/out" "$tmp/calls" >&2; echo "FAIL: $*" >&2; exit 1; }
run() {
  local result="${1:?}" status=0; shift
  bash "$tmp/invoker" --update "$@" > "$tmp/out" 2>&1 || status=$?
  case "$result:$status" in
    ok:0|fail:[1-9]*) : ;; *) report_fail "expected $result, got $status" ;;
  esac
}
log() { rg -q "$1" "$tmp/out" || report_fail "missing output: $1"; }
no_log() { if rg -q "$1" "$tmp/out"; then report_fail "unexpected output: $1"; fi; }
file_is() { [[ $(cat -- "$1") == "$2" ]] || report_fail "wrong contents: $1"; }
restored() {
  cmp "$app/sbx.sh" "$tmp/invoker"
  cmp "$bin/sbx-core" "$tmp/old-core"
  file_is "$bin/sbx" old-wrapper
  file_is "$app/panel.json" old-panel
  file_is "$app/custom-nodes.json" old-nodes
  [[ $(stat -c %a "$app/custom-nodes.json") == 600 ]]
  file_is "$app/traffic.db" old-db
  file_is "$sb/config.json" old-config
  file_is "$sb/rulesets/cache" old-cache
  file_is "$app/custom-nft.conf" old-nft
  file_is "$app/policy.nft" old-policy
  file_is "$init/sing-box" old-sing-box-unit
  file_is "$init/sbx-firewall" old-firewall-unit
  [[ ! -e "$init/sbx-panel" && ! -e "$app/.upgrade-transaction" && ! -e "$sb/config.json.candidate" ]]
}
# A stale dispatcher and direct (legacy) dispatch must both fail, even forced.
for component in script core; do
  reset
  case $component in
    script) printf 'APP_VERSION="3.0.100"\n' > "$app/sbx.sh" ;;
    core) printf '#!/usr/bin/env bash\necho sbx-core v3.0.100\n' > "$bin/sbx-core" ;;
  esac
  run fail --force
  log '拒绝降级'
  if SBX_SCRIPT_SHA256=$(sha256sum "$tmp/candidate" | cut -d' ' -f1) \
    bash "$tmp/candidate" --apply-update "$MOCK_PIN" --force > "$tmp/out" 2>&1; then report_fail 'direct downgrade'; fi
  log '拒绝降级'
  [[ ! -e $app/.upgrade-transaction ]]
  if rg -q '^service |^core 1 config-migrate$' "$tmp/calls"; then report_fail 'mutation before version gate'; fi
done
echo 'PASS: installed script and backend block forced downgrade at both entry points'
reset
# Different explicit hashes for the invoking file and candidate; binary mirror
# may serve bytes, but never receives script or checksum requests.
SBX_SCRIPT_SHA256=$(sha256sum "$tmp/invoker" | cut -d' ' -f1) \
SBX_UPDATE_SHA256=$(sha256sum "$tmp/candidate" | cut -d' ' -f1) \
SBX_RAW_BASE=https://mirror.invalid/bin run ok
log '升级完成'
cmp "$app/sbx.sh" "$tmp/candidate"
cmp "$bin/sbx-core" "$tmp/artifacts/sbx-core-linux-amd64"
file_is "$app/traffic.db" old-db
file_is "$app/custom-nodes.json" new-nodes
[[ $(rg -c '/releases/latest$' "$tmp/calls") == 1 ]]
[[ $(rg -c "^curl .+/releases/download/v3[.]0[.]40/" "$tmp/calls") == 3 ]]
[[ $(rg -c '^curl https://mirror.invalid/bin/sbx-core-linux-amd64$' "$tmp/calls") == 1 ]]
! rg -q 'service sbx-firewall stop|unexpected rc-update' "$tmp/calls"
[[ ! -e "$app/.upgrade-transaction" ]]
echo 'PASS: pinned distribution, split hashes, mirror isolation and commit'

reset
SBX_UPDATE_SHA256=$(printf '%064d' 3) run fail
log '候选脚本不匹配显式哈希'; restored
! rg -q 'service .* stop' "$tmp/calls"
reset
MOCK_FAIL=lookup run fail
log '无法解析官方 Release tag'; restored
! rg -q 'curl .*raw.githubusercontent.com' "$tmp/calls"
reset
printf '\ncorrupt\n' >> "$tmp/artifacts/sbx.sh"
run fail; log '分发脚本校验失败'; restored
reset
printf '%064d  sbx-core-linux-amd64\n' 4 > "$tmp/artifacts/SHA256SUMS"
run fail; log 'sbx-core 校验失败'; restored
! rg -q 'service .* stop' "$tmp/calls"
echo 'PASS: pin or integrity failures cannot mutate a healthy install'

for failure in apt nft; do
  reset
  MOCK_FAIL=$failure run fail
  if [[ "$failure" == apt ]]; then
    log 'APT 依赖预检失败'
    if rg -q '^nft ' "$tmp/calls"; then report_fail 'nft checked after failed APT check'; fi
  else
    log 'nftables 不可用'
    rg -q '^nft list tables$' "$tmp/calls"
  fi
  rg -q '^apt --simulate check$' "$tmp/calls"
  if rg -q '^service |^core 1 config-migrate$' "$tmp/calls"; then report_fail 'mutation after failed preflight'; fi
  no_log '已恢复原文件'; restored
  [[ -e "$tmp/sing-box" && -e "$tmp/sbx-panel" ]]
done
echo 'PASS: read-only APT and nftables preflight abort before live upgrade'

for failure in kernel database ports ss; do
  reset
  MOCK_FAIL=$failure run fail
  restored
  if rg -q 'service .* stop|config-migrate' "$tmp/calls"; then report_fail 'late preflight'; fi
  diag=("$app"/.sbx-failure.*)
  [[ ${#diag[@]} == 1 && $(stat -c %a "${diag[0]}") == 600 ]]
  rg -qx 'stage=(kernel-check|node-ports|database)' "${diag[0]}"
  rg -qx 'outcome=not-applied' "${diag[0]}"
  if rg -q 'sensitive-stderr' "${diag[0]}" "$tmp/out"; then report_fail 'leaked stderr'; fi
done
echo 'PASS: kernel, node and ss failures abort before stop with private diagnostics'

for failure in migrate start health policy wrapper; do
  reset
  MOCK_FAIL=$failure run fail
  log '已恢复原文件并验证'; no_log '升级完成'; restored
  rg -qx 'outcome=rolled-back' "$app"/.sbx-failure.*
  [[ -e "$tmp/sing-box" && -e "$tmp/sbx-panel" ]]
done
reset
# Candidate script identical to installed script; changed backend still runs
# migration, node commit, service health, and verified rollback.
cp "$tmp/invoker" "$tmp/artifacts/sbx.sh"
(cd "$tmp/artifacts"; sha256sum sbx.sh > sbx.sh.sha256)
MOCK_FAIL=health run fail
rg -q '^core 1 config-migrate$' "$tmp/calls"
rg -q '^core 1 node commit$' "$tmp/calls"
log '已恢复原文件并验证'; restored
reset
rm "$tmp/sbx-panel"
MOCK_FAIL=health run fail
log '已恢复原文件并验证'; restored
[[ -e "$tmp/sing-box" && ! -e "$tmp/sbx-panel" ]]
echo 'PASS: failed migrate/start/HTTP health restore files and prior service states, including backend-only changes'

reset
MOCK_FAIL=health-all run fail
log '无法确认回滚完成'; no_log '已恢复原文件'; no_log '升级完成'
[[ -d "$app/.upgrade-transaction/snapshot" ]]
: > "$tmp/calls"
run fail; log '请先检查'
reset
MOCK_FAIL=marker run fail
log '访问控制恢复未完成'; no_log '已恢复原文件'
file_is "$app/access-transition.nft" recovery
[[ -e "$app/custom-nodes.json.candidate" && -d "$app/.upgrade-transaction/snapshot" ]]
: > "$tmp/calls"
run fail; log '存在未完成的访问控制事务'
echo 'PASS: failed recovery remains explicit and does not overwrite a pending access transaction'

reset
cat "$tmp/artifacts/sbx.sh.sha256" >> "$tmp/dup"
cat "$tmp/dup" >> "$tmp/artifacts/sbx.sh.sha256"
run fail; log '分发脚本校验失败'; restored
reset
cp "$tmp/candidate" "$tmp/artifacts/sbx.sh"
printf '\n# distinct release bytes\n' >> "$tmp/artifacts/sbx.sh"
(cd "$tmp/artifacts"; sha256sum sbx.sh > sbx.sh.sha256)
SBX_RELEASE_TAG="$MOCK_PIN" run ok
! rg -q '/releases/latest$' "$tmp/calls"
echo 'PASS: duplicate manifest rejected and explicit pin bypasses ref discovery'

# Use the real add_snell kernel block; stop at the ensuing node prompt.
sed '/^main "\$@"$/d' "$tmp/invoker" > "$tmp/kernel-driver"
cat >> "$tmp/kernel-driver" <<'MOCK'
init_colors
detect_platform
curl() {
  [[ "$1 $2 $3" == '-q --globoff -fsSL' && "$*" == *'--proto =https --proto-redir =https'* ]] || return 98
  while (($#)); do
    if [[ "$1" == -o ]]; then cp -- "$MOCK_TMP/kernel.tar.gz" "$2"; return; fi
    shift
  done
  return 98
}
sb_expected_sha() { sha256sum "$MOCK_TMP/kernel.tar.gz" | cut -d' ' -f1; }
pick_port() { echo 23456; }
prompt_port() { echo 'prompt reached' >> "$MOCK_TMP/calls"; return 1; }
if [[ "$1" == fresh ]]; then
  install_sing_box force
else
  add_snell 5
fi
MOCK
mkdir "$tmp/archive"
cat > "$tmp/archive/sing-box" <<'MOCK'
#!/usr/bin/env bash
kernel=new
case "$1" in
  version)
    ver=1.14.9
    [[ "$MOCK_FAIL" != unsupported ]] || ver=1.13.0
    printf 'sing-box version %s\n' "$ver"
    [[ "$MOCK_FAIL" != version ]] ;;
  check)
    printf 'check kernel %s\n' "$kernel" >> "$MOCK_TMP/calls"
    [[ "$*" == "check -c $SBX_ROOT/etc/sing-box/config.json" && "$MOCK_FAIL" != check && "$MOCK_FAIL" != restore ]] ;;
  *) exit 98 ;;
esac
MOCK
printf new-lib > "$tmp/archive/libcronet.so"
tar czf "$tmp/kernel.tar.gz" -C "$tmp/archive" sing-box libcronet.so
printf '#!/usr/bin/env bash\necho sing-box version 1.13.0\n' > "$tmp/old-kernel"
touch "$tmp/kernel-test"
reset_kernel() {
  reset
  install -m 0711 "$tmp/old-kernel" "$bin/sing-box"
  printf old-lib > "$bin/libcronet.so"
  chmod 0600 "$bin/libcronet.so"
  printf stale-backup > "$bin/sing-box.bak"
  kernel_txn="$bin/.sing-box-transaction"
}
run_kernel() {
  local expected="$1" mode="${2:-snell}" status=0
  bash "$tmp/kernel-driver" "$mode" > "$tmp/out" 2>&1 || status=$?
  [[ "$expected" == "$status" ]] || report_fail "kernel expected $expected, got $status"
  if [[ "$status" != 0 ]]; then
    if rg -q '^prompt reached$' "$tmp/calls"; then report_fail 'node prompt reached after kernel failure'; fi
    no_log 'sing-box 安装完成'
  fi
  file_is "$bin/sing-box.bak" stale-backup
  file_is "$sb/config.json" old-config
}
kernel_restored() {
  cmp "$bin/sing-box" "$tmp/old-kernel"
  file_is "$bin/libcronet.so" old-lib
  [[ $(stat -c %a "$bin/sing-box") == 711 && $(stat -c %a "$bin/libcronet.so") == 600 ]]
}
for failure in version unsupported check restart status; do
  reset_kernel
  MOCK_FAIL=$failure run_kernel 1
  log '已恢复 sing-box 替换前的文件及服务状态'
  kernel_restored
  [[ -e "$tmp/sing-box" && ! -e "$kernel_txn" ]]
  if [[ "$failure" == restart || "$failure" == status ]]; then
    [[ $(rg '^restart kernel ' "$tmp/calls") == $'restart kernel new\nrestart kernel old' ]]
  elif rg -q '^restart kernel ' "$tmp/calls"; then
    report_fail 'restarted before completing kernel checks'
  fi
done
reset_kernel
rm "$tmp/sing-box"
MOCK_FAIL=restart run_kernel 1
kernel_restored
rg -q '^service sing-box stop$' "$tmp/calls"
[[ ! -e "$tmp/sing-box" && ! -e "$kernel_txn" ]]
reset_kernel
rm "$bin/sing-box" "$bin/libcronet.so"
MOCK_FAIL=check run_kernel 1 fresh
[[ ! -e "$bin/sing-box" && ! -e "$bin/libcronet.so" && ! -e "$kernel_txn" ]]
reset_kernel
run_kernel 0
cmp "$bin/sing-box" "$tmp/archive/sing-box"
file_is "$bin/libcronet.so" new-lib
rg -q '^prompt reached$' "$tmp/calls"
[[ -e "$tmp/sing-box" && ! -e "$kernel_txn" ]]
echo 'PASS: kernel version, capability, config and restart checks restore bytes and prior service state'

for failure in restore rollback-restart; do
  reset_kernel
  MOCK_FAIL=$failure run_kernel 1
  log '无法确认 sing-box 回滚完成'; no_log '已恢复 sing-box'
  cmp "$kernel_txn/old/sing-box" "$tmp/old-kernel"
  file_is "$kernel_txn/old/libcronet.so" old-lib
  file_is "$bin/libcronet.so" old-lib
  if [[ "$failure" == rollback-restart ]]; then kernel_restored; fi
  run fail; log '存在未完成的内核升级'
done
echo 'PASS: unverified kernel rollback retains actual backups and blocks further updates'
