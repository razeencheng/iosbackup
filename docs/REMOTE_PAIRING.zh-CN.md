# 远程 USB 配对助手

NAS 所在主机没有可用的 USB 口，或设备不便插到 NAS 旁边时，可以借助「远程 USB 配对助手」：
把 iPhone/iPad 插到**同一网络内任意一台 Windows、macOS 或 Linux 电脑**上，由桌面上的
助手程序把本机 USB muxer 通过加密隧道暴露给 NAS。配对在 NAS 视角执行，配对记录落
NAS 的 `/var/lib/lockdown`，之后即使拔掉电脑，NAS 仍可通过 Wi-Fi（自动备份）继续使用该设备。

## 工作原理

```
┌─────────────┐  wss 隧道   ┌──────────────────────────┐
│ 助手桌面机   │◄──────────►│ NAS 容器                  │
│ (Windows/   │ MUX_DATA   │  remote-mux-bridge        │
│  macOS/     │            │  伪 usbmuxd socket        │
│  Linux)     │            │  /var/run/usbmuxd-remote  │
│ 本机 muxer  │            │  idevicepair（配对在 NAS） │
└─────────────┘            └──────────────────────────┘
      │ USB                            │ /var/lib/lockdown
      ▼                                ▼
   iPhone/iPad                     配对记录持久化
```

- 助手把本机 muxer（Windows 的 AMDS `tcp://127.0.0.1:27015`；macOS/Linux 的系统
  `usbmuxd` socket `/var/run/usbmuxd`）经 wss 反向隧道暴露给 NAS。
- NAS 容器内的 remote-mux-bridge 在伪 usbmuxd socket 上转发 usbmux 协议字节流；
  容器内的 `idevice_id`/`idevicepair`/`ideviceinfo` 经 `USBMUXD_SOCKET_ADDRESS`
  使用该 socket，就像设备插在 NAS 上一样。
- 隧道凭一次性凭证建立：页面创建会话得到 8 位配对码（字符集 `23456789ABCDEFGHJKMNPQRSTUVWXYZ`，约 40 bit 熵；10 分钟有效、单次消费），助手
  用配对码换取会话 token 后建立 wss 连接。token 绑定会话，仅可用于隧道。
- 配对完成后，容器自动调用 `idevice_wifi_sync` 打开设备侧的
  `EnableWifiConnections`，让 NAS 后续经 Wi-Fi 与设备通信。

## 启用方式

助手**默认开启**，无需额外配置。如需关闭（同时停用 `/assistant/ws` 与 `/api/assistant/exchange`）：

```yaml
environment:
  IOSBK_ASSISTANT_ENABLED: "false"
```

容器启动后，页面顶栏菜单会出现「添加设备」。

## 配对步骤

1. **NAS 页面**：打开「添加设备」，选择助手所在电脑的平台（Windows/macOS/Linux）。
   页面生成一条单行命令并显示 8 位配对码。
2. **桌面电脑**：插上 iPhone/iPad（解锁、信任弹窗先不点），按页面给出的命令执行。
   - Windows（PowerShell）：
     ```powershell
     iex (iwr 'https://<NAS>/static/assistant-install.ps1' -UseBasicParsing).Content
     # 或直接下载 Release 中的 iosbk-assistant-windows-amd64.zip 后：
     .\iosbk-assistant.exe install --server https://<NAS>:9000 --code <CODE>
     ```
   - macOS/Linux：
     ```bash
     curl -fsSL https://<NAS>/static/assistant-install.sh | sh -s -- --server https://<NAS>:9000 --code <CODE>
     # 或直接下载 Release 产物后：
     ./iosbk-assistant install --server https://<NAS>:9000 --code <CODE>
     ```
3. 设备弹出「信任此电脑 / 允许配件连接」时点击信任并输入锁屏密码。
4. NAS 页面显示「配对完成」后即可拔掉电脑，之后按常规 Wi-Fi 备份流程使用。

## 前置条件与限制

- 桌面电脑与 NAS 必须网络互通（能访问 NAS 的 9000 端口）。
- Windows 需要已安装 Apple Devices（Microsoft Store）或 iTunes（AMDS 服务监听
  27015 端口）；助手检测不到时会给出 `winget install Apple.AppleDevices` 提示。
  **不要求安装完整 iTunes。**
- macOS/Linux 需要系统 usbmuxd（macOS 内置；Linux `sudo apt install usbmuxd`）。
- 自签名/HTTP 部署：助手加 `--insecure` 跳过 TLS 校验（仅限可信网络）。
- 每次一条隧道；最多同时 4 个待配对会话；配对码 10 分钟过期、单次消费。
- 配对完成后会自动开启设备侧的 Wi-Fi 同步，并把配对记录同步到 NAS，无需再手动配置。

## 安全边界

- 配对码只展示在已登录的页面上，且仅存哈希；助手与 NAS 之间不传输配对记录。
- 配对码 8 位、32 字符集（约 40 bit 熵），10 分钟有效、单次消费；兑换端点不做限速，
  安全性依赖码本身的熵——10 分钟内即便每秒 1000 次猜测，撞中概率仍 < 10⁻⁶。
- 隧道帧协议为 `[magic 0xA7][type][len:4B BE][payload]`（type 0x01-0x06），
  仅承载 usbmux 协议字节流与流控制（CLAIM/MUX_DATA/MUX_OPEN/MUX_CLOSE/PING/PONG）。
- 会话 token 以 HMAC 签名、随会话过期；隧道关闭即失效。
- 配对流程本身复用 NAS 既有的 idevicepair 路径，不触碰 SystemConfiguration.plist。
- 配对记录仅在 NAS 缺失时经隧道传输，写入权限 0600；读取遵循「普通用户优先」：
  Linux `/var/lib/lockdown` 与 Windows `%ProgramData%\Apple\Lockdown` 普通用户可读，
  macOS 为 root-only，助手会打印具体的 sudo 命令而不是静默失败。

## 构建与打包

- 助手为自包含的 Go 程序（`cmd/iosbk-assistant`），仅使用标准库。
- 镜像编译全部五个目标（windows/amd64、darwin/amd64+arm64、linux/amd64+arm64），
  并在 `/assistant/download?os=<windows|darwin|linux>&arch=<amd64|arm64>` 提供下载。
- `tools/idevice_wifi_sync.c` 在 Dockerfile 的 builder 阶段编译，由 deps-analyzer 阶段收集。
