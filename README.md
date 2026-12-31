<p align="center"><img src="internal/webui/static/icons/icon-192.png" width="76" alt="SBX"></p>
<h1 align="center">SBX</h1>
<p align="center">在一台 Linux 服务器上管理 sing-box 节点、端口转发和流量。</p>
<p align="center"><a href="#快速安装">快速安装</a> · <a href="#升级与恢复">升级与恢复</a> · <a href="https://github.com/k6nfmm7dbr-commits/sbx/releases/latest">最新版本</a> · <a href="docs/build.md">源码构建</a></p>

Web 面板内嵌在 `sbx-core`，手机和电脑均可使用。数据保存在服务器本地，无需另外部署 Web 服务或数据库。支持 systemd 和 OpenRC。

## 快速安装

使用 **root** 在 Bash 中执行。需要 Bash 4+、curl、CA 证书、`sha256sum` 和支持 nftables 的 Linux 内核。已有 sing-box 配置请先备份，安装器会管理配置、服务和防火墙规则。

```bash
(
  set -eu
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

1. 保存终端显示的地址和令牌。新装默认监听所有 IPv4 地址，随机选择空闲端口。非交互安装不打印令牌，可用 `sbx` 菜单查看。
2. 在安全组和防火墙放行所需端口。浏览器打开 `http://服务器公网IPv4:面板端口/` 登录。
3. 在「配置」添加节点并分享，或在「转发」添加端口规则。

> 面板默认使用明文 HTTP。建议将管理端口限制为可信来源，并在公网登录前配置 HTTPS。随机端口不能替代访问控制。下载文件和校验和来自同一发布源，不等同于独立签名。

## 面板功能

| 页面 | 功能 |
| --- | --- |
| 总览 | 实时上下行、流量、连接和在线 IP。IPv4 地址按离线数据标注省份 |
| 趋势 | 按日查看节点汇总、转发汇总和单条转发历史，两类流量分开计量 |
| 节点 | 切换节点或转发规则查看日历。代理节点可查看已识别的访问域名，纯端口转发不采集域名 |
| 配置 | 管理、批量添加、分享节点，设置 DNS、限速、在线 IP 上限、来源地区和目的服务策略，配置 Telegram Bot |
| 转发 | 目标可填 IP 或域名，TCP、UDP 或双协议；支持 IP/CIDR 允许或禁止名单、IPv4 省份多选、在线 IP 上限和双向限速 |

支持 VLESS + Reality、Shadowsocks 2022、Trojan、AnyTLS、Snell v5/v6、SOCKS5。分享链接和导出文件含有凭据，请勿公开。使用自签证书时请注意客户端的证书验证设置。

每日流量、原始速率样本和已采集的节点域名明细均不按天数清理。每节点每天单列最多 5,000 个新域名，超过后新名称归入「其它域名」，仍计入流量和次数。已有明细不会被合并或删除。请定期检查磁盘、备份数据库；历史查询分批加载。转发需开启对应地址族的 IP 转发，在线 IP 依赖 conntrack。详见[端口转发](docs/forwarding.md)。

## 升级与恢复

```bash
sbx --version         # 查看版本
sbx --doctor          # 诊断磁盘、数据库、服务与发布源
sbx --backup          # 配置与数据库一致性快照（含凭据，保存在 /var/backups）
sbx --update          # 升级到最新稳定 Release
sbx --upgrade-status  # 查看未完成的升级
```

**旧分支安装器首次迁移**：将上方安装命令最后的 `bash sbx.sh` 换成 `bash sbx.sh --update --force`，执行整段。已迁移至 v3.0.34 的服务器可直接执行 `sbx --update`。

升级可能短暂中断服务。请单独备份配置及 SQLite 数据库，事务回滚不代替数据备份。若升级中断，请先查看状态，再按[升级恢复](docs/upgrade-recovery.md)操作，勿手动删除事务目录。

从 v3.0.35 起，首次安装已写出配置但服务注册或启动失败时，排除故障后可执行 `sbx --repair-install`。若命令尚未注册，使用同版本已校验的安装器执行 `bash sbx.sh --repair-install`。

## 文档

[安装选项](docs/install-options.md) · [常用命令与排错](docs/guide.md) · [访问控制](docs/access-control.md) · [OpenRC 日志](docs/openrc-logs.md) · [构建和测试](docs/build.md)

SBX 自有代码使用 [MIT](LICENSE) 许可证。第三方组件及数据见[许可说明](docs/THIRD_PARTY_NOTICES.md)。
