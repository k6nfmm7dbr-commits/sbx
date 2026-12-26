<p align="center"><img src="internal/webui/static/icons/icon-192.png" width="88" alt="SBX"></p>
<h1 align="center">SBX</h1>
<p align="center">轻量的 sing-box 节点管理面板</p>
<p align="center">
  <a href="LICENSE"><img alt="License MIT" src="https://img.shields.io/badge/License-MIT-26734d?style=flat-square"></a>
  <a href="go.mod"><img alt="Go 1.27.5" src="https://img.shields.io/badge/Go-1.27.5-087a96?style=flat-square"></a>
  <img alt="Linux" src="https://img.shields.io/badge/Platform-Linux-343840?style=flat-square">
</p>

SBX 在 Linux 服务器上管理 sing-box 节点。面板内置在 `sbx-core` 中，使用 SQLite 保存节点配置、流量历史和转发记录，不需要单独部署前端或数据库。

当前版本：**SBX v3.0.33**。默认内核为 [sing-box 1.14.9](https://github.com/SagerNet/sing-box/releases/tag/v1.14.9)。

## 快速安装

在服务器上使用 **root** 执行。需要 Bash 4+、curl、CA 证书、`sha256sum`、systemd 或 OpenRC，以及 nftables。

```bash
( f=$(mktemp) && trap 'rm -f "$f"' EXIT && curl -qfsS https://raw.githubusercontent.com/k6nfmm7dbr-commits/sbx/main/sbx.sh -o "$f" && bash "$f" )
```

安装器默认：

- 监听所有 IPv4 地址；
- 自动选择空闲面板端口；
- 自动生成面板访问令牌；
- 保留已有安装的节点、面板配置和流量历史。

安装完成后，按终端显示的地址和令牌登录面板。云安全组和服务器防火墙需要放行面板端口；创建节点后，还需要放行对应的节点端口。

> 面板默认使用 HTTP 明文。公网部署建议限制管理端口来源 IP，或在前面配置 HTTPS。随机端口不是安全边界。

安装选项和手动校验方式见 [安装选项](docs/install-options.md)。

## 功能

### 节点管理

- 创建、编辑、暂停、删除和分享节点；
- 支持批量添加节点；
- 统一显示节点实时速率、连接数、在线 IP 和地区；
- 节点详情提供每日流量日历和历史统计；
- 节点在线 IP 按 IPv4 离线 Geo 数据显示省份，无法识别的地址显示未知；
- 支持节点 DNS、SNI、连接探测和访问策略配置；
- 节点流量历史永久保留，不限制为最近 180 天。

### 支持协议

| 协议 | 分享链接 | 单节点导出 |
| --- | :---: | --- |
| VLESS + Reality | ✓ | sing-box JSON |
| Shadowsocks 2022 | ✓ | sing-box JSON |
| Trojan | ✓ | sing-box JSON |
| AnyTLS | ✓ | sing-box JSON |
| Snell v5 / v6 | ✓ | Surge 配置 |
| SOCKS5 | ✓ | sing-box JSON |

分享链接和导出文件含有凭据，请妥善保管。Trojan 和 AnyTLS 的自签证书导出配置可能包含 `insecure: true`。

### 端口转发

面板支持 TCP、UDP 和 TCP+UDP 端口转发：

- 显示监听端口、公网 IPv4/IPv6、目标地址和端口；
- 支持来源 IP 允许名单、禁止名单和 CIDR；
- 支持全国 35 个省级地区限制；
- 支持在线 IP 数量限制；
- 支持独立的上行和下行限速；
- 显示在线 IP、地区、TCP/UDP 连接数；
- 独立记录今日、昨日、累计流量和实时速率；
- 提供无限制的每日历史记录和历史日历；
- 支持规则启停、编辑、删除和单规则流量重置。

端口转发**不采集访问域名**，也不提供流量配额、月度配额或配额提醒。加密连接中的最终域名无法通过普通 TCP/UDP 转发可靠识别。

详细说明见 [端口转发](docs/forwarding.md)。

### 运行与升级

- systemd 和 OpenRC 服务管理；
- 升级前检查配置、端口、服务和健康状态；
- 升级失败自动回滚并保留故障阶段记录；
- SQLite 流量数据和节点配置在升级时保留；
- 支持 SSH 运维和可选的飞书流量日报；
- 支持 Telegram Bot 的节点和转发查询入口（不包含转发配额提醒）。

## 常用命令

| 命令 | 用途 |
| --- | --- |
| `sbx` | 打开管理菜单，查看令牌、端口、服务和通知配置 |
| `sbx --panel-url` | 查看面板地址 |
| `sbx --show` | 在终端查看流量统计 |
| `sbx --update` | 更新安装器和后端，保留配置与历史 |
| `sbx --upgrade-status` | 查看中断的升级事务 |
| `sbx --uninstall` | 进入卸载流程 |

## 数据与限制

- 流量按每日记录保存，不限制历史天数；
- 面板显示今日、昨日和累计流量，不再显示“本月流量”；
- IPv4 省份识别使用内置离线数据，不查询第三方在线接口；
- IPv6 通常无法映射到内置省份时显示未知；
- 端口转发只能看到连接四元组，不能可靠得到加密隧道内的最终域名；
- 速率、在线连接和实时状态依赖采样时服务正常运行。

## 使用文档

[安装选项](docs/install-options.md) · [节点管理与常见问题](docs/guide.md) · [访问控制](docs/access-control.md) · [端口转发](docs/forwarding.md) · [升级恢复](docs/upgrade-recovery.md) · [OpenRC 日志](docs/openrc-logs.md) · [源码构建与测试](docs/build.md)

## 许可

SBX 自有代码使用 [MIT 许可证](LICENSE)。sing-box、规则数据及其他依赖的许可见[第三方说明](docs/THIRD_PARTY_NOTICES.md)。
