<p align="center"><img src="internal/webui/static/icons/icon-192.png" width="88" alt="SBX"></p>
<h1 align="center">SBX</h1>
<p align="center">轻量的 sing-box 节点管理面板</p>
<p align="center">
  <a href="LICENSE"><img alt="License MIT" src="https://img.shields.io/badge/License-MIT-26734d?style=flat-square"></a>
  <a href="go.mod"><img alt="Go 1.27.5" src="https://img.shields.io/badge/Go-1.27.5-087a96?style=flat-square"></a>
  <img alt="Linux" src="https://img.shields.io/badge/Platform-Linux-343840?style=flat-square">
</p>
<p align="center"><a href="#快速安装">快速安装</a> · <a href="#面板预览">面板预览</a> · <a href="#功能特性">功能特性</a> · <a href="#常用命令">常用命令</a> · <a href="#使用文档">使用文档</a></p>

SBX 在一台 Linux 服务器上管理 sing-box。用手机或电脑打开面板，就能添加节点、查看每个节点的用量、限制网速和在线 IP 数量。面板内嵌在 `sbx-core` 中，历史数据保存在本机 SQLite，无需单独部署前端或数据库。

当前版本 **SBX v3.0.32**，默认内核 [sing-box 1.14.9](https://github.com/SagerNet/sing-box/releases/tag/v1.14.9)。升级前请将手工规则和事务管理的配置文件保存为普通文件，符号链接会被拒绝。

## 快速安装

在服务器上用 **root** 执行。需要 Bash 4+、curl、CA 证书、`sha256sum`、systemd 或 OpenRC，以及可用的 nftables。安装器会管理 sing-box 配置和防火墙规则，已有部署请先备份。

```bash
( f=$(mktemp) && trap 'rm -f "$f"' EXIT && curl -qfsS https://raw.githubusercontent.com/k6nfmm7dbr-commits/sbx/ad7436ada9fd0c4e6429bdb92d436ba98d8239d7/sbx.sh -o "$f" && echo "f0a4b6a37675059fdb4a08b1ce50f5402413813a59ff586161709885fc138bd6  $f" | sha256sum -c - && bash "$f" )
```

1. **保存地址和令牌。** 首次安装默认监听所有 IPv4 地址，随机选择空闲端口。记下安装结束时显示的面板地址和访问令牌。
2. **打开面板。** 在云安全组和服务器防火墙放行该 TCP 端口，用浏览器访问 `http://服务器公网IPv4:面板端口/`，输入令牌即可登录。
3. **创建节点。** 总览空白时直接点「添加节点」，或进入「配置 → 添加节点」。保存后放行对应的节点端口，点「分享」获取客户端链接。

> 随机端口仍可能被扫描发现。面板默认使用明文 HTTP，建议限制管理端口的来源 IP，并为公网登录配置 HTTPS。

<details>
<summary>查看安装校验原理与手动安装步骤</summary>

上方命令先校验固定版本的引导脚本。引导脚本再解析最新的 [dist 分支](https://github.com/k6nfmm7dbr-commits/sbx/tree/dist)，从同一提交获取并校验正式安装器和后端。下面的手动步骤需要 Git，可在执行前查看本次对应的提交和摘要。同源校验不能替代独立签名。

```bash
(
  set -euo pipefail
  umask 077
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  cd "$tmp"
  repo=k6nfmm7dbr-commits/sbx
  ref=$(git ls-remote --exit-code "https://github.com/$repo.git" refs/heads/dist)
  rev=${ref%%$'\t'*}
  [[ "$rev" =~ ^[0-9a-f]{40}$ ]]
  base="https://raw.githubusercontent.com/$repo/$rev"
  curl -q --globoff --proto '=https' -fsS -o sbx.sh "$base/sbx.sh"
  curl -q --globoff --proto '=https' -fsS -o sbx.sh.sha256 "$base/sbx.sh.sha256"
  mapfile -t sums < sbx.sh.sha256
  [[ ${#sums[@]} -eq 1 ]]
  read -r hash name extra <<< "${sums[0]}"
  [[ "$hash" =~ ^[0-9a-fA-F]{64}$ && "$name" == sbx.sh && -z "$extra" ]]
  printf '%s  sbx.sh\n' "${hash,,}" | sha256sum -c -
  printf '分发提交 %s\n安装器 SHA-256 %s\n' "$rev" "$hash"
  env SBX_DIST_SHA="$rev" SBX_SCRIPT_SHA256="$hash" bash ./sbx.sh
)
```

</details>

## 面板预览

![桌面端总览，展示实时上下行、连接和各节点的用量](docs/images/overview.png)

<p align="center">
  <img src="docs/images/mobile-light.png" width="30%" alt="手机浅色总览">
  <img src="docs/images/mobile-dark.png" width="30%" alt="手机深色总览">
  <img src="docs/images/access.png" width="30%" alt="节点访问控制">
</p>
<p align="center"><sub>手机浅色与深色总览 · 节点访问控制 · 图中均为演示数据</sub></p>

## 功能特性

| 入口 | 可以做什么 |
| --- | --- |
| 总览 | 查看实时上传和下载速率、今日及累计流量、TCP 连接、UDP 会话和在线 IP |
| 趋势与节点 | 按天或节点查看用量，已删除节点的历史记录单独保留 |
| 节点管理 | 新建、编辑、暂停和分享节点，支持一次批量添加 1–50 个 |
| 节点策略 | 分别设置限速、在线 IP 上限和节点 DNS |
| 访问控制 | 选择允许或禁止的目的服务，单独设置允许连入的来源地区 |
| 规则数据 | 检查更新、预览受影响的节点、应用或回退规则 |
| SSH 运维 | 设置飞书流量日报、管理服务、更新和恢复中断的升级 |

## 支持协议

| 协议 | 分享链接 | 单节点导出 |
| --- | :---: | --- |
| VLESS + Reality | ✓ | sing-box JSON |
| Shadowsocks 2022 | ✓ | sing-box JSON |
| Trojan | ✓ | sing-box JSON |
| AnyTLS | ✓ | sing-box JSON |
| Snell v5 / v6 | ✓ | Surge 配置 |
| SOCKS5 | ✓ | sing-box JSON |

JSON 只含一个节点的出站配置，需合入客户端的 `outbounds` 数组。Trojan 和 AnyTLS 默认使用自签证书，导出的 `insecure: true` 会关闭服务端证书验证。分享链接和文件含有凭据，请妥善保管。

## 常用命令

| 命令 | 用途 |
| --- | --- |
| `sbx` | 打开管理菜单，查看令牌、修改端口、管理服务或配置日报 |
| `sbx --panel-url` | 查看面板地址，不显示令牌 |
| `sbx --show` | 在终端查看流量统计 |
| `sbx --update` | 更新安装器和后端，保留节点、面板设置与流量历史 |
| `sbx --upgrade-status` | 查看中断的升级事务 |
| `sbx --uninstall` | 进入卸载流程 |

## 使用文档

[安装选项](docs/install-options.md) · [节点管理与常见问题](docs/guide.md) · [访问控制](docs/access-control.md) · [升级恢复](docs/upgrade-recovery.md) · [OpenRC 日志](docs/openrc-logs.md) · [源码构建与测试](docs/build.md)

## 许可

SBX 自有代码使用 [MIT 许可证](LICENSE)。sing-box、规则数据及依赖的许可见[第三方说明](docs/THIRD_PARTY_NOTICES.md)。
