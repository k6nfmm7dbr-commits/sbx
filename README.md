<p align="center"><img src="internal/webui/static/icons/icon-192.png" width="104" height="104" alt="SBX"></p>
<h1 align="center">SBX</h1>
<p align="center"><strong>在 Linux 上管理 sing-box 节点，按节点看流量、限速和在线 IP。</strong></p>
<p align="center"><a href="#快速安装">快速安装</a> · <a href="#添加节点">添加节点</a> · <a href="#日常管理">日常管理</a> · <a href="#升级与恢复">升级与恢复</a> · <a href="LICENSE">MIT</a></p>

## 这是什么

SBX 管理一台 Linux 服务器上的 sing-box。用 SSH 安装和维护服务，在浏览器里添加节点、查看用量和设置访问范围。Web 面板嵌在 `sbx-core` 里，流量历史保存在本机 SQLite，不需要另外部署数据库或前端服务。

- **总览**：查看实时速率、今日和累计流量、TCP 连接、UDP 会话及在线 IP。
- **趋势 / 节点**：按天和节点查看用量，区分当前节点与已删除节点的历史记录。
- **配置**：添加、编辑和分享节点，设置单节点 DNS、服务访问范围和来源地区。

## 快速安装

建议在全新的 Linux 服务器上安装。SBX 会管理 sing-box 配置、系统服务和 nftables 规则。已有部署请先备份配置和数据库。

需要 root 权限、systemd 或 OpenRC，以及可用的 nftables。发布前在 Debian 和 Alpine 虚拟机上验证安装、升级和回滚。以下命令需要 Bash 4+、Git、curl、CA 证书和 `sha256sum`。

**在服务器的 root Bash 里执行**。这段命令先固定 [dist 分支](https://github.com/k6nfmm7dbr-commits/sbx/tree/dist)的提交，校验安装器，再从同一提交安装。示例将管理面板绑定到本机 `127.0.0.1:18080`，不向公网开放管理端口。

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
  env SBX_DIST_SHA="$rev" SBX_SCRIPT_SHA256="$hash" \
    SBX_INSTALL_LISTEN=127.0.0.1 SBX_INSTALL_PORT=18080 bash ./sbx.sh
)
```

校验文件与脚本来自同一个仓库，能核对下载内容，不能替代独立签名。`SBX_DIST_SHA` 是分发提交，`SBX_SCRIPT_SHA256` 是本地脚本的摘要，两者不可混用。

### 第一次登录

1. 保存安装完成时显示的访问令牌。需要重看时，在服务器运行 `sbx`，进入「系统设置与运维 → 面板设置与统计维护」。
2. 在自己的电脑上新开一个终端，运行下方命令，把 `user@server` 换成你的 SSH 登录地址。保持连接。
3. 用浏览器打开 `http://127.0.0.1:18080/`，输入访问令牌。

```bash
ssh -N -L 18080:127.0.0.1:18080 user@server
```

如果服务器的 `18080` 已占用，请同时修改安装命令里的端口和 SSH 命令中最后一个端口。也可以在服务器上配置 HTTPS 反向代理，供手机和电脑访问。

> 不指定监听参数时，首次安装默认监听 `0.0.0.0` 并自动选端口。面板本身使用明文 HTTP，请勿直接暴露到公网。无人值守安装和内核版本选择见[安装选项](docs/install-options.md)。

## 添加节点

登录后打开 **配置 → 添加节点**，选协议、填写名称和端口，保存后点该节点的 **分享**。要一次建多个同类节点，选「批量添加」，每批最多 50 个。使用云服务器时，请按需放通节点端口。

| 协议 | 分享方式 |
| --- | --- |
| VLESS + Reality | 分享链接、sing-box JSON |
| Shadowsocks 2022 | 分享链接、sing-box JSON |
| Trojan、AnyTLS | 分享链接、sing-box JSON |
| Snell v5 / v6 | 分享链接、Surge 配置 |
| SOCKS5 | 分享链接、sing-box JSON |

JSON 文件只包含一个节点的出站配置，合入客户端的 `outbounds` 数组使用。它不是完整客户端配置，也不是在线订阅。Trojan 和 AnyTLS 默认使用自签证书，导出的 `insecure: true` 表示客户端不会验证服务端证书。请妥善保管分享链接和导出文件。

如果分享链接里的地址不对，在服务器运行 `sbx`，进入「系统设置与运维 → 分享地址（域名 / IP）」修改。

## 日常管理

在总览里点节点的「管理」调整限速和在线 IP 数量。要限制节点能访问的服务，打开「配置 → 访问控制」：

- **仅允许所选服务**：只放行名单内的服务和你开启的例外。
- **禁止访问所选服务**：拒绝匹配到的流量，其他流量按原路由处理。
- **来源地区**：限制哪些来源 IP 能连接这个节点，和服务范围分开设置。

第三方规则可能漏掉部分域名，也可能因共享 IP 段误拦。更新前请查看影响范围，详见[访问控制和规则数据](docs/access-control.md)。

| SSH 命令 | 用途 |
| --- | --- |
| `sbx` | 打开管理菜单，设置面板端口、服务或飞书日报 |
| `sbx --panel-url` | 只显示面板地址，不显示令牌 |
| `sbx --show` | 在终端查看流量统计 |
| `sbx --update` | 升级安装器和后端 |
| `sbx --uninstall` | 进入卸载流程 |

## 升级与恢复

用 root 执行 `sbx --update`。升级会保留节点、面板设置和流量历史，期间服务可能短暂中断。相同版本号也可能有新构建，请以升级完成时显示的分发提交为准。

如果升级中断，先运行 `sbx --upgrade-status`。确认有待恢复的升级事务后，按[恢复说明](docs/upgrade-recovery.md)操作。不要手动删除事务目录。升级快照不包含 SQLite 历史库，不能替代日常备份。

## 从源码构建

`main` 提供与发布版对应的源码，`dist` 存放安装器、七种架构的 Linux 二进制和校验文件。Web 资源已内嵌，编译后端不需要 Node.js。

```bash
git clone https://github.com/k6nfmm7dbr-commits/sbx.git
cd sbx
CGO_ENABLED=0 go build -trimpath -o sbx-core ./cmd/sbx-core
./sbx-core version
```

使用 Go 1.27.5 或更高版本。后端和面板测试分别运行，面板测试还需 Node.js 22 和 npm。

```bash
go test ./...
npm ci --prefix tests --ignore-scripts --no-audit --no-fund
npm test --prefix tests
```

## 许可

SBX 自有代码按 [MIT](LICENSE) 开源。sing-box、规则数据和其他依赖保留各自的许可，见[第三方说明](THIRD_PARTY_NOTICES.md)。
