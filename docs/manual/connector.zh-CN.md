# 使用远程 USB 连接器

[English](connector.md) · [返回操作手册](../OPERATIONS.zh-CN.md)

当 NAS 或容器主机没有可用的 USB 口，或不便把 iPhone/iPad 直接插到 NAS 旁边时，可以使用远程 USB 连接器。把设备插到同一网络内任意一台 Windows、macOS 或 Linux 电脑上，运行 `iosbk-connector` 将本机 USB muxer 经 WebSocket 隧道桥接到 NAS。NAS 在容器内执行配对（`idevicepair`），也可直接走这条远端 USB 隧道完成首次整机备份，并自动开启设备侧的 Wi-Fi 同步，拔线后即可转为无线备份。

> [!NOTE]
> 远程 USB 连接器默认开启（`IOSBK_CONNECTOR_ENABLED=true`），Linux、macOS 与 Windows（x64）端均已完成真机验证。如需禁用，可显式设置 `IOSBK_CONNECTOR_ENABLED=false`。

## 工作原理

```text
+------------------+  WSS 隧道   +------------------------------+
| 桌面电脑          |<---------->| NAS 容器                     |
| iosbk-connector  |  MUX_DATA  |  remote-mux-bridge           |
| 本机 muxer       |            |   /var/run/usbmuxd-remote    |
+------------------+            |  idevicepair / idevicebackup2|
        | USB                   +------------------------------+
        v                                     | /var/lib/lockdown
  iPhone / iPad                               v
                                       配对记录（0600）
```

1. `iosbk-connector` 将电脑本机 muxer（Windows AMDS `tcp://127.0.0.1:27015` 或 macOS/Linux `/var/run/usbmuxd`）经 WebSocket 反向隧道桥接到 NAS。
2. 容器内的 `remote-mux-bridge` 监听伪 usbmuxd socket（`/var/run/usbmuxd-remote`）。容器内的 `idevice_id`、`idevicepair`、`ideviceinfo`、`idevicebackup2` 和 `idevice_wifi_sync` 通过 `USBMUXD_SOCKET_ADDRESS` 访问该 socket，操作方式与直插 NAS 的设备一致。
3. 已登录的 Web 页面生成一次性 8 位配对码（31 字符集，10 分钟有效，单次消费）。`iosbk-connector` 用配对码换取单次有效的 256-bit 随机不透明会话令牌，并通过 `Authorization: Bearer` 请求头建立隧道。
4. 配对成功后，容器自动调用 `idevice_wifi_sync on` 开启设备侧的 `EnableWifiConnections`，并在 NAS 尚未保存该设备记录时向电脑请求 `<UDID>.plist` 配对记录，以便拔线后继续走 Wi-Fi 备份。

## 配置与开关（可选）

该功能默认开启（Docker Compose 与群晖 `.spk` 套件均开箱可用），页面顶栏菜单和空状态引导卡片直接提供 **添加远程设备** 入口。仅在需要关闭该功能或指定自定义下载镜像时，才需要在 Compose 环境变量中配置并重建容器：

```yaml
environment:
  # 可选：设为 "false" 可隐藏界面入口，并使所有连接器端点返回 403
  # IOSBK_CONNECTOR_ENABLED: "false"
  # 可选：内网或访问 GitHub 较慢时指定自定义下载目录
  # IOSBK_CONNECTOR_DOWNLOAD_BASE_URL: "https://mirror.example.com/iosbk-connector"
```

## 配对与备份步骤

![添加远程设备（远程 USB 连接器）弹窗，展示已连接的连接器与电脑平台选择](images/20-iosbk-connector-zh.png)

1. **在 Web UI 中**，打开 **添加远程设备** 并选择电脑操作系统（Windows、macOS 或 Linux）。页面会创建会话并生成一行安装与连接命令。
2. **在桌面电脑上**，解锁 iPhone/iPad 并使用支持数据传输的 USB 线连接电脑，然后执行页面给出的命令：
   - Windows — 打开 **PowerShell**（5.1 及以上，不要在传统命令提示符 `cmd.exe` 中执行）：
     ```powershell
     powershell -ExecutionPolicy Bypass -Command "& ([scriptblock]::Create((iwr 'http://<NAS>:9000/static/connector/install.ps1' -UseBasicParsing))) -Server 'http://<NAS>:9000' -Code '<CODE>' -Version 'vX.Y.Z'"
     ```
   - macOS 或 Linux — 打开 **终端（Terminal）**：
     ```bash
     curl -fsSL 'http://<NAS>:9000/static/connector/install.sh' | sh -s -- --server 'http://<NAS>:9000' --code '<CODE>' --version 'vX.Y.Z'
     ```
   安装脚本会自动从对应版本的 GitHub Release 下载 `iosbk-connector` 与 `iosbk-connector-sha256sums.txt`（非正式版构建回退到 `releases/latest/download`，配置了 `IOSBK_CONNECTOR_DOWNLOAD_BASE_URL` 时优先使用自定义地址），校验 SHA-256 后安装（若本机已存在同版本二进制则直接复用），并启动 `iosbk-connector connect`。
3. **在 iPhone/iPad 上**，弹出“信任此电脑”提示时点击 **信任** 并输入锁屏密码。
4. **在 Web UI 中**，等待对话框提示 **配对完成**。建议保持数据线连接先完成首次整机 USB 备份，之后拔线即可按[Wi-Fi 备份指南](wifi.zh-CN.md)继续无线备份。

## 查看与断开已连接的连接器

随时打开 **添加远程设备** 弹窗，可在顶部的 **已连接的连接器** 卡片中查看当前接入的远程电脑（主机名或平台、来源 IP、连接时间及已桥接的 USB 设备列表）。同一时刻仅支持一条连接器隧道；如需切换其他电脑，先点击卡片右侧的 **断开** 按钮（或在连接器终端按 `Ctrl+C` 停止进程）即可。

## 前置条件与限制

- 运行 `iosbk-connector` 的电脑必须能访问 NAS 的 Web 服务端口（Compose 默认 `9000`）。若在服务前置了带前置认证或 SSO 的反向代理（如 Authelia、Authentik、Cloudflare Access），请为 `/static/connector/install.sh`、`/static/connector/install.ps1`、`/api/connector/exchange` 和 `/connector/ws` 放行 `bypass`（并透传 WebSocket `Upgrade` 与 `Authorization` 头），或直接使用局域网地址连接。
- Windows 需要监听 `127.0.0.1:27015` 的 Apple Mobile Device Service（AMDS）。从 Microsoft Store 安装 **Apple Devices**（`winget install 9NP83LWLPZ9K --source msstore` 或访问 `https://apps.microsoft.com/detail/9np83lwlpz9k`），或安装 **Windows 版 iTunes**（`https://www.apple.com/itunes/download/win64`），安装后打开一次确保 AMDS 服务已启动。
- macOS 内置 `usbmuxd`；Linux 需要安装并启动 `usbmuxd`（如 `sudo apt install usbmuxd && sudo systemctl enable --now usbmuxd`）。
- 自签名 HTTPS 部署可在可信局域网内附加 `--insecure`（Windows 为 `-Insecure`）。
- 同一时刻仅允许一条活跃隧道；最多同时保留 8 个待配对会话；配对码 10 分钟过期且单次有效。打开 **添加远程设备** 弹窗顶部可直接查看当前已连接的连接器（主机名、平台、IP 及桥接设备），并支持一键断开后再切换其他电脑。
- 配对记录同步会优先通过本机 `usbmuxd` / AMDS 的 `ReadPairRecord` RPC 读取，在 macOS、Windows 与 Linux 上通常以普通用户权限即可完成（无需 `sudo` 或完全磁盘访问权限）。仅当本机 muxer 无法直接返回时才回退读取系统 lockdown 目录（macOS 的 `/var/db/lockdown` 受 root 与完全磁盘访问权限保护，回退失败时终端与页面会给出带 `sudo <iosbk-connector 路径> connect` 的提示）。
- 若电脑无法直连 GitHub，可将 Release 中的连接器二进制与 `iosbk-connector-sha256sums.txt` 放到内网 HTTP(S) 服务中并配置 `IOSBK_CONNECTOR_DOWNLOAD_BASE_URL`，或手动下载二进制后直接执行 `iosbk-connector connect --server <URL> --code <CODE>`。

## 安全边界

- 配对码仅在已登录页面展示，服务端仅存 SHA-256 哈希，兑换一次即消费。
- 会话令牌为 256-bit 密码学随机不透明密钥，服务端仅存 SHA-256 哈希并以恒定时间比对，仅经 `Authorization: Bearer` 请求头传输，单次有效，隧道占用、关闭或进入终态后无法重连复用。
- 隧道在 WebSocket 二进制帧内封装固定应用帧（`[magic 0xA7][type:1B][len:4B BE][payload]`，协议版本 `1`），仅承载 usbmux 字节流与控制消息，具备 RFC 6455 握手校验与读写超时保护。
- 服务端安装配对记录时显式拒绝 `SystemConfiguration`，仅接受本次会话主动请求的 UDID，校验大小上限与 XML / 二进制 `bplist00` 结构，通过原子私有写入落盘（`0600` 权限），且永不覆写本地已有记录。

## 构建与分发

- `cmd/iosbk-connector` 是零第三方依赖的自包含 Go 程序，仅使用标准库。
- 主 Docker 镜像不内嵌桌面连接器二进制。正式发布通过 GitHub Releases 分发五平台静态二进制（`windows/amd64`、`darwin/amd64`、`darwin/arm64`、`linux/amd64`、`linux/arm64`）与 `iosbk-connector-sha256sums.txt`。
- `tools/idevice_wifi_sync.c` 随主镜像编译，用于在配对后切换设备的 `EnableWifiConnections`。
