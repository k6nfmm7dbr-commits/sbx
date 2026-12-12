# OpenRC 日志轮转

OpenRC 的 sing-box 和 sbx-panel 服务会追加写入 `/var/log/sing-box.log` 和 `/var/log/sbx-panel.log`。SBX 不改系统的日志轮转设置。长期运行时，可安装并启用系统的 `logrotate` 定时任务，然后把下面的内容保存为 `/etc/logrotate.d/sbx`：

```text
/var/log/sing-box.log /var/log/sbx-panel.log {
    daily
    maxsize 20M
    rotate 7
    missingok
    notifempty
    compress
    copytruncate
}
```

`copytruncate` 保留进程正在写的文件，不需要重启服务；复制和截断之间可能丢掉少量新日志。`maxsize` 在每次运行 logrotate 时检查，不是实时大小上限。可先运行 `logrotate -d /etc/logrotate.d/sbx` 检查配置（不写文件）。
