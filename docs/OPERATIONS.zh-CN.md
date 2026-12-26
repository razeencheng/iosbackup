# 操作手册

[English](OPERATIONS.md) · [返回 README](../README.zh-CN.md)

这套手册适合在家中自己部署和管理 iOS Backup 的用户，步骤已对照当前代码、界面和已有测试记录核对。普通 Linux 主机使用 Docker Compose，群晖另有安装指南；中英文包含相同的操作内容。第一次使用，建议从带截图的[快速开始](QUICKSTART.zh-CN.md)入手。

首次启用计划前，请**在非关键设备上完成一次 USB 备份** ，并**按完整设备备份预留空间** 。目前还没有通过本手册完成真机恢复的成功记录。备份任务是否完成、文件清单能否读取、能否恢复到设备，需要分别检查。

## 选择你要完成的任务

| 任务 | 完成后应能确认 |
|---|---|
| [开始前确认环境与支持边界](manual/overview.zh-CN.md) | 判断 Linux/NAS、权限和功能成熟度是否适合自己 |
| [安装、登录与更换管理员密码](manual/installation.zh-CN.md) | 创建全新实例并检查版本和持久化目录 |
| [在群晖 DSM 部署](manual/synology.zh-CN.md) | 核对 Container Manager、Compose、USB 与目录权限 |
| [连接 USB 并完成首次备份](manual/usb-backup.zh-CN.md) | 按手机提示输入密码或确认信任、配对、开始备份并确认备份结果 |
| [使用远程 USB 连接器](manual/connector.zh-CN.md) | 通过同一网络内的另一台电脑桥接 USB 完成配对与首次备份 |
| [设置自动备份](manual/scheduling.zh-CN.md) | 设置时间窗、间隔、电量和充电条件并观察一次执行 |
| [启用并验证 Wi-Fi 备份](manual/wifi.zh-CN.md) | 用电脑准备手机、与 NAS 配对、测试无线备份，失败时改用 USB |
| [管理备份加密与密码](manual/encryption.zh-CN.md) | 区分四类密码，处理已有加密备份和接管限制 |
| [查看本地备份和导出清单](manual/backup-browser.zh-CN.md) | 手机离线时读取，区分读取时间，搜索有限预览并下载已保存的完整 CSV |
| [历史恢复点与完整导出](manual/backup-history.zh-CN.md) | 新设备默认保留 2 份正常备份、固定重要版本、检查、导出、关闭/重开及容量说明 |
| [设置并验证通知](manual/notifications.zh-CN.md) | 保存规则、检查测试送达、观察真实事件 |
| [用快捷指令触发备份](manual/shortcuts.zh-CN.md) | 生成带令牌的链接，在快捷指令里一键开始备份 |
| [配置解锁伴侣实现夜间自动授权](manual/unlock-companion.zh-CN.md) | 绑定局域网蓝牙伴侣，在服务端不保存锁屏密码的前提下完成夜间定时备份授权 |
| [管理设备和存储](manual/device-storage.zh-CN.md) | 移除设备、重新添加、检查空间和保留副本 |
| [恢复手机数据：总览与准备](manual/restore.zh-CN.md) | 先保护现有备份，查看 Finder / Apple Devices 的前提与待验证范围 |
| [备份、迁移和恢复部署实例](manual/instance-recovery.zh-CN.md) | 同时保护主密钥、配置、配对记录和备份集 |
| [升级与回滚](manual/upgrade.zh-CN.md) | 固定镜像版本，验证升级结果并保留回退路径 |
| [评估实验操作](manual/experimental.zh-CN.md) | 了解解包、删除、整机恢复的启用条件、风险和已验证范围 |
| [按症状排错](manual/troubleshooting.zh-CN.md) | 根据页面和日志先做简单检查，再决定重试或求助 |
| [查配置、路径和生效方式](manual/configuration.zh-CN.md) | 区分程序/Compose 默认值与设备设置 |
| [看懂状态、进度和错误](manual/states.zh-CN.md) | 看懂任务阶段、无活动超时，判断备份是否完成 |
| [排查高级 Wi-Fi / NAT 问题](manual/wifi-nat.zh-CN.md) | 仅在 USB 对照后调查跨网段和空闲连接 |

原[查看备份说明](manual/inspection.zh-CN.md)保留为兼容入口，指向新的本地备份浏览手册。

## v1.6.0 历史保存失败后，重启或升级前的操作

如果未加密备份已完成且快速检查通过，但日志出现 `backup.history_save_failed` 和 `invalid backup store metadata`，**请在重启、升级或再次备份前保留已传输的数据**。即使手机已传输完毕，恢复流程也可能清理未提交的工作目录。修复加密元数据并不会将该目录自动保存为历史备份。

1. 暂停定时任务，等待所有传输结束，记下失败的任务 ID。为备份和配置目录创建受保护的快照，包含隐藏文件。
2. 在快照的 `<备份根目录>/.iosbackup-history/v1/<设备 ID>/transactions/` 下，按 JSON 文件中的 `job_id` 匹配任务，不要只看时间戳。若阶段为 `work`，请在与 `transactions/` 同级的 `work/<事务 ID>/<设备 ID>/` 下查找备份。其他阶段请勿移动文件或修改目录索引。
3. 在受管理的备份根目录之外保存私密副本，保留设备目录名及所有子目录。检查 `Info.plist`、`Manifest.plist`、`Manifest.db` 和 `Status.plist` 是否齐全。`SnapshotState` 为 `finished` 不代表已验证可恢复性。删除任何数据前，请用兼容的备份读取工具验证副本。不要在公开问题中上传这些文件。

## 日常查看

在实际 Compose 部署目录运行，若端口已改变，请替换 `9000`：

```bash
docker compose ps
curl -fsS http://127.0.0.1:9000/healthz
curl --user iosbackup http://127.0.0.1:9000/api/version
docker compose logs --tail=200 iosbackup
```

curl 会提示输入管理员密码。`/healthz` 只确认 HTTP 能响应，不能证明设备就绪、磁盘可写或备份可恢复。日志含可能的设备与网络信息，分享前脱敏；当前没有公开日志下载 API。

## 始终保留的访问与数据边界

容器使用特权模式与宿主机网络，需要 USB/udev 挂载。只在可信主机和受限局域网/VPN 部署，保持认证开启，不要暴露到公网。跨网络访问使用合适的 HTTPS 与访问控制。

长期保存 `/backups`、整个 `/configs`（包括默认 `secret_key`、密码与摘要）、`/var/lib/lockdown`，以及所有使用的 Compose 配置文件和外部凭据。管理员密码、主密钥、备份密码、配对记录与用户数据都不能放入公开 Issue。容器镜像不包含这些数据。Core、Experimental 的边界见[功能状态](FEATURE_STATUS.zh-CN.md)。

## 文档和验证材料

- [贡献者开发指南](DEVELOPMENT.zh-CN.md)与[离线测试指南](TESTING_GUIDE.md)：复现软件检查；不等于设备兼容性或恢复保证。
- [支持范围](../SUPPORT.md)、[隐私](PRIVACY.md)、[安全报告](../SECURITY.md)：普通问题先准备脱敏环境和日志；漏洞按私密渠道报告。

标注“源码核对”的步骤已对照代码检查；“已有真机记录”仅说明记录中的设备和版本做过相应操作。其他设备也需要单独测试。
