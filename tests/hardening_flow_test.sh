#!/usr/bin/env bash
# hardening_flow_test.sh — 安装器加固测试（审计项「Shell 注入」+「sbx.sh 远程脚本
# 执行风险」）：
#   1) 提取真实的 env-validation 区块，验证 SBX_GH_PROXY / SBX_RAW_BASE / SBX_ROOT /
#      SBX_SCRIPT_SHA256 / SBX_SB_VERSION 的格式白名单
#   2) 端到端跑真实安装器（--version，无副作用），验证 SBX_SCRIPT_SHA256 自校验的
#      通过 / 不匹配 / 被篡改 三条路径确实会拦截
# 测试的逻辑与发布安装器里的逻辑同源（区块提取 + 真实入口）。
set -u
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TPL="$ROOT/sbx.sh"
PASS=0; FAIL=0

ck() { # ck <名称> <期望rc> <实际rc>
  if [[ "$3" == "$2" ]]; then PASS=$((PASS+1)); echo "  [PASS] $1";
  else FAIL=$((FAIL+1)); echo "  [FAIL] $1 (期望 rc=$2 实得 rc=$3)"; fi
}

TMPD=$(mktemp -d)
trap 'rm -rf "$TMPD"' EXIT

sed -n '/^# >>> env-validation/,/^# <<< env-validation/p' "$TPL" > "$TMPD/env.sh"
sed -n '/^# >>> checksum-helpers/,/^# <<< checksum-helpers/p' "$TPL" > "$TMPD/sum.sh"
grep -q 'validate_env()' "$TMPD/env.sh" || { echo "未找到 validate_env（模板标记被破坏？）"; exit 1; }
grep -q 'sha256_of()' "$TMPD/sum.sh"    || { echo "未找到 sha256_of（模板标记被破坏？）"; exit 1; }

cat > "$TMPD/prelude.sh" <<'PRE'
err() { echo "[err] $*" >&2; }
ok()  { echo "[ok] $*" >&2; }
PRE
cat "$TMPD/prelude.sh" "$TMPD/sum.sh" "$TMPD/env.sh" > "$TMPD/lib.sh"
# 主 shell 也 source 一份：下面的端到端用例需要 sha256_of 计算夹具哈希
# （此前只在 chk_env 的子 shell 里 source，导致 GOOD 为空、"哈希匹配"用例
#  退化成"未提供哈希"而假通过）。
# shellcheck disable=SC1090
source "$TMPD/lib.sh"

echo "== hardening_flow_test =="

# ---------------- 1. 环境变量格式白名单 ----------------
# 每个用例都在子 shell 内设置变量，避免赋值前缀在函数调用上的语义差异。
chk_env() { # chk_env <名称> <期望rc> <变量名> <值>
  local rc=0
  ( export "$3=$4"; source "$TMPD/lib.sh"; validate_env >/dev/null 2>&1 ) || rc=$?
  ck "$1" "$2" "$rc"
}

chk_env "未设置 GH_PROXY → 通过"            0 SBX_GH_PROXY ""
chk_env "合法 https 代理 → 通过"            0 SBX_GH_PROXY "https://ghfast.top/"
chk_env "明文 http 代理 → 拒绝"             1 SBX_GH_PROXY "http://127.0.0.1:8080"
chk_env "缺少 scheme → 拒绝"                1 SBX_GH_PROXY "ghfast.top/"
chk_env "含空格 → 拒绝"                     1 SBX_GH_PROXY "https://a b/"
chk_env "含反引号 → 拒绝"                   1 SBX_GH_PROXY 'https://a/`id`'
chk_env "含命令替换 → 拒绝"                 1 SBX_GH_PROXY 'https://a/$(id)'
chk_env "含分号 → 拒绝"                     1 SBX_GH_PROXY "https://a/;rm -rf /"

chk_env "合法 RAW artifact 镜像 → 通过"     0 SBX_RAW_BASE "https://mirror.example/sbx/artifacts"
chk_env "RAW 镜像缺 scheme → 拒绝"           1 SBX_RAW_BASE "mirror.example/sbx/artifacts"
chk_env "RAW 镜像含控制/引号字符 → 拒绝"     1 SBX_RAW_BASE 'https://mirror.example/$(id)'

chk_env "合法沙箱前缀 → 通过"               0 SBX_ROOT "/tmp/sbx-sandbox"
chk_env "相对路径 → 拒绝"                   1 SBX_ROOT "tmp/sandbox"
chk_env "含 .. → 拒绝"                      1 SBX_ROOT "/tmp/../../etc"
chk_env "含空格 → 拒绝"                     1 SBX_ROOT "/tmp/a b"

chk_env "合法 sha256 → 通过"                0 SBX_SCRIPT_SHA256 "$(printf 'a%.0s' {1..64})"
chk_env "过短 sha256 → 拒绝"                1 SBX_SCRIPT_SHA256 "abcd"
chk_env "非十六进制 sha256 → 拒绝"          1 SBX_SCRIPT_SHA256 "$(printf 'z%.0s' {1..64})"

chk_env "合法版本号 → 通过"                 0 SBX_SB_VERSION "1.14.0"
chk_env "合法预发布版本 → 通过"             0 SBX_SB_VERSION "1.14.0-rc.1"
chk_env "非法版本号 → 拒绝"                 1 SBX_SB_VERSION "v1.14.0;rm -rf /"

# ---------------- 2. 脚本自校验（端到端，走真实入口） ----------------
SELF="$TMPD/sbx.sh"
cp "$TPL" "$SELF"
GOOD=$(sha256_of "$SELF")

run_self() { # run_self <期望rc> <名称> [哈希]
  local rc=0
  if [[ -n "${3:-}" ]]; then
    SBX_SCRIPT_SHA256="$3" bash "$SELF" --version >/dev/null 2>&1 || rc=$?
  else
    bash "$SELF" --version >/dev/null 2>&1 || rc=$?
  fi
  ck "$2" "$1" "$rc"
}

run_self 0 "未提供哈希 → 跳过校验，正常执行" 
run_self 0 "哈希匹配 → 通过并执行" "$GOOD"
run_self 1 "哈希不匹配 → 中止" "$(printf 'b%.0s' {1..64})"

printf '# tampered\n' >> "$SELF"
run_self 1 "脚本被篡改（哈希已变）→ 检出并中止" "$GOOD"

# 被拦截时不得输出成功话术
OUT=$(SBX_SCRIPT_SHA256="$(printf 'b%.0s' {1..64})" bash "$SELF" --version 2>&1 || true)
if [[ "$OUT" == *"完整性校验失败"* ]]; then PASS=$((PASS+1)); echo "  [PASS] 拦截时给出明确原因";
else FAIL=$((FAIL+1)); echo "  [FAIL] 拦截时未给出明确原因: $OUT"; fi
if [[ "$OUT" != *"SBX v"* ]]; then PASS=$((PASS+1)); echo "  [PASS] 拦截时不输出成功话术";
else FAIL=$((FAIL+1)); echo "  [FAIL] 拦截时仍输出了成功话术"; fi

rc=0
OUT=$(SBX_SCRIPT_SHA256="$GOOD" bash -s -- --version < "$TPL" 2>&1) || rc=$?
ck "显式哈希 + stdin → 拒绝" 1 "$rc"
[[ "$OUT" == *'fd 或 stdin'* && "$OUT" != *'SBX v'* ]]; ck "拒绝 stdin 时不给成功输出" 0 $?
rc=0
OUT=$(SBX_SCRIPT_SHA256="$GOOD" bash /proc/self/fd/7 --version 7<"$TPL" 2>&1) || rc=$?
ck "显式哈希 + Linux fd 普通文件入口 → 拒绝" 1 "$rc"
[[ "$OUT" == *'fd 或 stdin'* ]]; ck "拒绝 fd 时给出明确提示" 0 $?
rc=0
OUT=$(SBX_GH_PROXY=http://mirror.invalid SBX_RAW_BASE=http://mirror.invalid SBX_RAW_URL=bad \
    SBX_CORE_BIN=./bad SBX_SB_BIN=./bad SBX_RESOLV_CONF=../bad SBX_RESOLVCONF_HEAD=../bad \
    SBX_RELEASE_TAG='' SBX_SCRIPT_SHA256='' bash "$TPL" --version 2>&1) || rc=$?
ck "非法环境变量整体拒绝" 1 "$rc"
for name in SBX_GH_PROXY SBX_RAW_BASE SBX_RAW_URL SBX_CORE_BIN SBX_SB_BIN SBX_RESOLV_CONF SBX_RESOLVCONF_HEAD SBX_RELEASE_TAG SBX_SCRIPT_SHA256; do
  [[ "$OUT" == *"$name"* ]]; ck "汇总报告 $name" 0 $?
done

echo "== 结果: PASS=$PASS FAIL=$FAIL =="
[[ "$FAIL" -eq 0 ]] || exit 1
