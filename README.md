<h1 align="center">SBX</h1>
<p align="center">Linux 上的 sing-box 节点与端口转发管理面板</p>
<p align="center"><a href="#快速安装">快速安装</a> · <a href="#面板功能">面板功能</a> · <a href="#升级与恢复">升级与恢复</a> · <a href="https://github.com/k6nfmm7dbr-commits/sbx/releases/latest">最新版本</a></p>

SBX 把 Web 面板内嵌在 `sbx-core` 中，流量和策略数据保存在服务器本地的 SQLite 数据库。用手机或电脑浏览器就能管理节点、配置转发、查看用量，无需另装 Web 服务器或数据库服务。

## 快速安装

使用 **root** 在 Bash 4+ 中执行。服务器需使用 systemd 或 OpenRC，内核支持 nftables，并具备 `curl`、CA 证书、`sha256sum` 和 `cmp`。如果已运行 sing-box，请先备份原配置，安装器会管理服务和防火墙规则。

```bash
(
  set -euo pipefail
  d=$(mktemp -d)
  trap 'rm -rf -- "$d"' EXIT
  cd "$d"
  base=https://github.com/k6nfmm7dbr-commits/sbx/releases/latest/download
  for f in sbx.sh sbx.sh.sha256; do
    curl -qfsSL --proto '=https' --proto-redir '=https' --retry 3 "$base/$f" -o "$f"
  done
  sha256sum sbx.sh | cmp - sbx.sh.sha256
  bash -n sbx.sh
  bash sbx.sh
)
```

脚本和校验和来自同一发布源，校验可发现文件损坏，但不等同于独立签名。

### 首次登录

1. **保存地址和令牌。** 新装默认监听所有 IPv4 地址，随机选择空闲端口并生成令牌。非交互安装不打印令牌，可在 SSH 中运行 `sbx`，进入「系统设置与运维 → 面板设置与统计维护」查看。
2. **打开面板。** 在云安全组和服务器防火墙中，仅向可信来源放行管理端口。运行 `sbx --panel-url` 可再次查看地址。
3. **创建第一条线路。** 在「配置」添加节点并获取分享链接，或在「转发」添加端口规则。按实际协议放行相应的 TCP 或 UDP 端口。

> 面板默认使用明文 HTTP。公网登录前建议配置 HTTPS。随机端口不能替代访问控制；令牌、分享链接和备份文件都应妥善保管。

## 面板功能

| 页面 | 主要操作 |
| --- | --- |
| 总览 | 查看实时上下行速率、今日和累计用量、连接数、在线 IP 及 IPv4 来源省份 |
| 趋势 | 分页查看节点汇总、转发汇总或单条转发规则的每日流量 |
| 节点 | 按日历查看节点或转发规则的用量，查看代理节点已识别的访问域名 |
| 配置 | 添加、批量管理和分享节点，设置 DNS、访问控制、限速和在线 IP 上限，配置 Telegram Bot |
| 转发 | 将 TCP、UDP 或双协议流量转到 IP 或域名，设置来源名单、省份限制和双向限速 |

**节点协议**：VLESS + Reality、Shadowsocks 2022、Trojan、AnyTLS、Snell v5/v6、SOCKS5。使用自签证书时，请核对客户端的证书验证设置。

### 域名转发

目标地址填 `relay.example.com`，端口单独填写。选择 IPv4 或 IPv6 后，可在规则详情查看「当前解析 IP」并手动刷新。

- 正常时约每 5 秒查询一次，解析失败后约 2 秒重试。上游 DNS 缓存和 TTL 可能延迟切换。
- 解析失败时，最近一次成功的地址最多沿用 5 分钟。没有有效缓存时，仅暂停该目标的新转发，解析恢复后自动恢复。
- 服务器需开启对应地址族的 IP 转发，在线 IP 统计依赖 conntrack。解析转发目标不等于采集客户端访问域名。

### 流量与历史

节点和端口转发分开计量。每日用量、原始速率样本及已采集的域名明细不按天数自动删除。每个节点每天最多单列 5,000 个不同域名，超出的新名称归入「其它域名」，流量和访问次数仍会累计。

数据会随使用时间增长。建议定期运行 `sbx --doctor` 查看磁盘余量和数据库大小，并将备份复制到服务器之外。

### 管理工具

「配置」新增 **IP 历史** 和 **备份恢复**。节点和转发都支持搜索、分组和批量操作。IP 记录和陌生地址提醒默认关闭。面板可生成分项恢复计划，实际恢复须在 SSH 停服确认；跨机加密迁移仅含流量历史。详见[管理工具使用说明](docs/panel-tools.md)。

## 升级与恢复

已使用 GitHub Release 的安装，建议先备份再升级。升级期间服务可能短暂中断。

```bash
sbx --backup && sbx --update
sbx --version
sbx --doctor
```

| 命令 | 用途 |
| --- | --- |
| `sbx` | 打开 SSH 运维菜单，管理面板、服务和飞书日报 |
| `sbx --show` | 在终端查看流量统计 |
| `sbx --backup` | 将配置和 SQLite 一致性备份保存到 `/var/backups/` 下的独立目录 |
| `sbx --doctor` | 检查服务就绪状态、DNS 异常、磁盘、数据库和发布版本 |
| `sbx --upgrade-status` | 查看中断的升级事务 |
| `sbx --repair-install` | 修复已生成配置但未完成服务注册或启动的首次安装 |

<details>
<summary>旧版更新提示 404 或「无法解析官方 dist 提交」</summary>

先退出旧 SSH 菜单，重新打开终端执行 `sbx --version`。已迁移到 v3.0.34 或更高版本时，直接运行 `sbx --update`。

若仍在使用旧分支安装器，先备份配置和数据库，再复制上方完整安装命令，将最后的 `bash sbx.sh` 改为 `bash sbx.sh --update --force`，执行一次即可迁移。
</details>

<details>
<summary>安装失败或升级中断</summary>

- 首次安装失败：排除故障后运行 `sbx --repair-install`。若 `sbx` 命令尚未注册，使用同版本、已校验的安装器运行 `bash sbx.sh --repair-install`。
- 升级中断：先运行 `sbx --upgrade-status`，按[升级恢复指南](docs/upgrade-recovery.md)操作。不要手动删除事务目录。升级回滚不能代替数据库备份。
</details>

## 文档

[安装选项](docs/install-options.md) · [节点管理与排错](docs/guide.md) · [访问控制](docs/access-control.md) · [端口转发](docs/forwarding.md) · [OpenRC 日志](docs/openrc-logs.md) · [构建与测试](docs/build.md)

## 许可

SBX 自有代码采用 [MIT 许可证](LICENSE)。第三方组件和数据见[第三方许可说明](docs/THIRD_PARTY_NOTICES.md)。
