# 配置、路径与生效方式

[English](configuration.md) · [返回手册](../OPERATIONS.zh-CN.md)

本页说明应用配置和随仓库提供的 `compose.yaml`。表中“Compose 默认”指使用该文件、未额外覆盖时的有效值。自定义镜像或覆盖配置可能使用不同的值。

## 修改配置并使其生效

设备设置和通知设置在 Web UI 保存后生效。进程参数统一在 `compose.yaml` 的 `services.iosbackup.environment` 中修改；镜像选择修改同一服务的 `image`。这些参数在启动时读取：先等待活动任务结束，再重建容器；单纯保存文件或执行 `docker compose restart` 不会更新容器环境。群晖用户在 Container Manager 项目的“YAML 配置”中修改并按界面提示重新部署。

普通参数直接填写值，例如 `PORT: "9000"`、`LOG_LEVEL: "INFO"`；只添加需要调整的项目，保留其他配置。默认密码和主密钥由程序生成并保存，无需填写凭据。

例如需要把准备阶段的等待时间改为 45 分钟时，在已有 Compose 文件的 `services.iosbackup.environment` 中添加下面一项，保留其他配置。不要用这个片段覆盖整个文件：

```yaml
services:
  iosbackup:
    environment:
      IOSBK_BACKUP_PREPARATION_TIMEOUT: "45m"
```

```bash
docker compose config --quiet
docker compose up -d --force-recreate iosbackup
docker compose logs --tail=100 iosbackup
curl -fsS --retry 12 --retry-connrefused --retry-delay 5 --retry-max-time 90 http://127.0.0.1:9000/healthz
```

若使用自定义端口，应替换 `9000`。配置校验不证明挂载、设备或密码可用；重启后重新登录、检查设备，再执行相应任务验证。不要分享 `docker compose config` 的完整输出，它可能展开主密钥。

## 进程环境变量

除密码和主密钥外，其他值本身通常不是凭据，但路径和网络范围仍可能暴露部署信息。布尔量只接受 `true` / `false`（不接受 `1` / `0`）。时长使用 `30s`、`10m`、`1h` 等格式；列出的超时均不能用零禁用。

| 变量 | 程序默认 | Compose 默认 | 用途和范围 |
|---|---|---|---|
| `IOSBK_LISTEN_ADDR` | `127.0.0.1` | `0.0.0.0` | 监听 IP 字面量，不接受主机名。 |
| `PORT` | `8080` | `9000` | 整数 1–65535；直接修改 environment 中的 PORT。 |
| `TZ` | `Asia/Shanghai` | 未设置（采用程序默认值） | IANA 时区，如 `UTC`、`Asia/Kolkata`、`America/New_York`；显式值无效时阻止启动。 |
| `LOG_LEVEL` | `INFO`（镜像 `WARN`） | `INFO` | DEBUG / INFO / WARN / ERROR；未知值回落 INFO。未通过 `compose.yaml` 覆盖时，容器镜像默认使用 `WARN`（备份失败摘要仍会在 `WARN` 级别输出）。设为 `DEBUG` 还会同时开启内置 `usbmuxd` 的详细日志（`-v`），日志中可能出现设备 UDID。直接修改 environment 中的 LOG_LEVEL。 |
| `IOSBK_CONFIGS_DIR` | `/configs` | `/configs` | 绝对目录且不能为 /；需可写、持久化。 |
| `IOSBK_BACKUPS_DIR` | `/backups` | `/backups` | 绝对目录且不能为 /；设备保存位置必须在此目录内。 |
| `IOSBK_PLIST_MAX_MIB` | `64` | `64` | 检查和浏览时单个 plist 输入及转换输出的解析上限，单位 MiB，整数 1–256。超限文件仍可保存、导入、导出。 |
| `IOSBK_AUTH_ENABLED` | `false` | `true` | true / false。推荐部署始终开启认证。 |
| `IOSBK_ADMIN_PASSWORD_FILE` | `未设置` | `未设置` | 可选自定义密码文件的绝对路径，去掉末尾一组 CR/LF 后长度须为 24–4096 字节；默认自动管理密码和摘要，见下文。 |
| `IOSBK_TRUST_DEVICE_ENABLED` | `false` | `false` | true / false；设备信任的可选开关。保持 `false`（默认）时每次登录都需要密码，且完全不会读写受信设备文件。 |
| `IOSBK_TRUST_DEVICE_DAYS` | `90` | `90` | 设备信任有效期（天），整数 `1`–`365`；仅在 `IOSBK_TRUST_DEVICE_ENABLED=true` 时生效。 |
| `IOSBK_SECRET_KEY` | `未设置` | `未设置` | 可选环境主密钥：标准 Base64 编码的恰 32 字节；与密钥文件覆盖互斥。 |
| `IOSBK_SECRET_KEY_FILE` | `未设置` | `未设置` | 可选主密钥文件的容器内绝对路径；均未设置时自动读取或首次创建 /configs/secret_key。 |
| `IOSBK_INSECURE_ALLOW_REMOTE` | `false` | `false` | true / false；认证关闭时允许非回环监听的显式例外，不是安全访问方式。 |
| `IOSBK_ENABLE_EXPERIMENTAL_OPERATIONS` | `false` | `false` | true / false；控制本地解包和删除备份；整机恢复仍有独立设备开关。 |
| `IOSBK_MAX_HEAVY_JOBS` | `1` | `1` | 整数 1–2；当前限制同时运行的备份任务，不能推断为所有实验操作的总并发限制。 |
| `IOSBK_PRESENCE_INTERVAL` | `4s` | `4s` | 1s–10m；设备发现与连接服务健康检查周期，不能证明传输活跃。 |
| `IOSBK_DEVICE_DISCONNECT_GRACE` | `30s` | `30s` | 5s–10m；设备短暂不可见的宽限期，不能恢复已经终止的任务。 |
| `IOSBK_BACKUP_AUTHORIZATION_TIMEOUT` | `5m` | `5m` | 1s–24h；等待手机授权期间连续无活动的期限。 |
| `IOSBK_BACKUP_INACTIVITY_TIMEOUT` | `10m` | `10m` | 1s–24h；发送或接收阶段连续无活动的期限。 |
| `IOSBK_BACKUP_PREPARATION_TIMEOUT` | `30m` | `30m` | 1s–24h；建立会话/等待手机处理阶段连续无活动的期限。 |
| `IOSBK_SCHEDULER_INTERVAL` | `30s` | `30s` | 1s–24h；检查自动备份条件的周期，不是设备备份间隔。 |
| `IOSBK_WIFI_BACKEND` | `netmuxd` | `netmuxd` | 仅支持 `netmuxd`（或留空）；Wi-Fi 后端。旧值 `usbmuxd2` 及其他非法值都会在启动阶段快速报错退出（`event=config.invalid_wifi_backend`），在 `restart: unless-stopped` 策略下会持续重启直到删除该变量或改为 `netmuxd`。 |
| `IOSBK_NETMUXD_LOG_LEVEL` | `warn` | `warn` | error / warn / info / debug / trace；仅 netmuxd 日志。 |
| `IOSBK_WIFI_POWER_ASSERTION` | `true` | `true` | true / false；程序自动请求 Wi-Fi 防休眠，不要求用户持续亮屏；仍需按手机提示完成授权，不保证所有设备与网络均可无人值守。 |
| `IOSBK_MIN_FREE_BYTES` | `0` | `0` | 无符号 64 位整数（字节）；作为备前历史 GC 延后判断（`max(20 GiB, IOSBK_MIN_FREE_BYTES)` 叠加基线余量）与热工作副本预热门禁的叠加最低剩余空间门槛。它不替代文件系统配额，也不对手机端实际写入做硬拦截。 |
| `IOSBK_COPY_CONCURRENCY` | `auto` | `auto` | `auto` 或整数 `1`–`4`；准备历史备份工作副本或恢复副本时的并发分桶拷贝 worker 数。`auto` 在物理拷贝时使用 `1`（避免机械盘随机寻道抖动），在 Reflink 克隆时使用 `2`。 |
| `IOSBK_WARM_WORKDIR_MODE` | `auto` | `auto` | `auto` / `always` / `off`；控制备份封存后或闲时启动的纯内存瞬态热工作副本预热策略。`auto` 仅在同卷支持安全 Reflink 克隆（如 Btrfs/XFS）时自动预热；`always` 允许在满足 `IOSBK_WARM_MIN_FREE_BYTES` 余量门禁时执行物理拷贝预热；`off` 彻底关闭预热。 |
| `IOSBK_WARM_MIN_FREE_BYTES` | `21474836480`（20 GiB） | `21474836480`（20 GiB） | 无符号 64 位整数（字节，范围 `4 GiB`–`1 TiB`）；`IOSBK_WARM_WORKDIR_MODE=always` 执行物理拷贝预热时，在基线大小之外额外要求的最低剩余空间保护垫（要求可用空间达到 `max(2×基线, 基线 + 预留)`）。 |
| `IOSBK_CONNECTOR_ENABLED` | `true` | `true` | true / false；控制[远程 USB 连接器](connector.zh-CN.md)。默认开启，开放 `/api/connector/exchange`（一次性 8 位配对码）、`/connector/ws`（单次有效 Bearer 令牌）以及页面“添加远程设备”入口；设为 `false` 可彻底关闭。 |
| `IOSBK_CONNECTOR_DOWNLOAD_BASE_URL` | `—` | `—` | 可选的纯净 `http://` 或 `https://` 下载目录基址（存放五平台 `iosbk-connector` 二进制与 `iosbk-connector-sha256sums.txt`），用于内网或 GitHub 加速兜底；配置后会自动透传到页面生成的一行安装命令中。 |
| `IOSBK_WEBHOOK_ALLOW_CIDRS` | `—` | `—` | 逗号分隔的私网 CIDR；只放行必要范围，回环/链路本地等仍禁止。 |

认证启用时按下文规则使用已有密码，或为新实例生成密码；找回方法见[安装与登录](installation.zh-CN.md)。默认情况下，Web 会话有效期为 12 小时且保存在内存中，重启后需要重新登录；如显式开启可选的设备信任（`IOSBK_TRUST_DEVICE_ENABLED=true`），登录成功的浏览器还会获得长期设备凭据，见下文[设备信任](#设备信任可选默认关闭)。

镜像直接在 [compose.yaml](../../compose.yaml) 的 `services.iosbackup.image` 中设置，默认为 `ghcr.io/razeencheng/iosbackup:latest`。需要固定版本时，将该值改为官方版本标签或 digest；改回 `latest` 即可继续跟随更新。首次部署和自动初始化步骤见[安装指南](installation.zh-CN.md)。在 `environment` 中设置 `TZ`，统一控制备份时间窗、页面、通知及应用日志。修改时区后保留已填钟点，例如 `22:00–06:00` 改在新时区执行，请重新核对设备计划。备份间隔仍表示实际经过的小时数，历史时间的实际发生时刻不变。程序已嵌入时区数据，容器无需额外安装时区包。

## 高级凭据配置

默认部署无需设置本节变量。应用将专用配置目录设为 `0700`，生成的密码、摘要和主密钥文件为 `0600`。首次保存密码和密钥时，要求配置所在的**本地文件系统支持硬链接** ；不支持时启动报错，不自动退回可能覆盖现有文件的写入方式。NAS 的共享文件夹 ACL 也应限制为管理员访问。

默认主密钥 `secret_key` 与密文 `secrets.enc` 同在配置目录，方便完整备份；这种加密可以避免 API 输出和单独的密文文件直接暴露秘密，**不能抵御整个配置目录泄露** 。需要分开保管时，使用下述外部密钥文件，保护宿主机和备份同样必要。

### 管理员密码的读取顺序和自定义

1. 非空 `IOSBK_ADMIN_PASSWORD_FILE` 优先，路径必须是容器内的绝对文件路径；文件缺失、不可读或密码少于 24 字节时启动失败。
2. 没有自行指定密码文件时保留已有 `auth_credentials.json`；默认 `admin_password` 若也存在，必须与摘要匹配。
3. 只有默认 `admin_password` 时复用它并创建摘要。两者都不存在时才生成随机密码、受限文件和摘要；只有这一次会把密码写入日志。认证关闭时不生成管理员密码。

默认密码文件与摘要不匹配时，恢复匹配副本或改用单独创建并在配置中指定的密码文件；不要直接覆盖默认文件或删除摘要试错。需要更换管理员密码时，可以在**已经初始化的部署目录** 运行以下高级示例（仅本示例需要主机 OpenSSL）。配置目录通常属于容器 root，因此使用 sudo 写入，不更改整个目录属主：

```bash
sudo sh -c '
  set -eu
  umask 077
  set -C
  openssl rand -base64 32 > data/configs/custom_admin_password
'
```

此命令拒绝覆盖已有文件。若中途失败，先检查该新文件再处理，不修改原默认凭据。将下面一项合并到现有 Compose 的 `environment`，保留其他设置：

```yaml
services:
  iosbackup:
    environment:
      IOSBK_ADMIN_PASSWORD_FILE: "/configs/custom_admin_password"
```

随后执行本页开头的配置校验和容器重建，再用宿主机 `sudo cat data/configs/custom_admin_password` 读取新密码登录。不要公开输出。已选定自定义文件以后，文件内容变化需要重启；变量或挂载变化需要重建容器。将此项设为 `""` 会重新使用保留的默认密码，不会把自定义密码自动写回摘要。

### 自定义主密钥

- 非空 `IOSBK_SECRET_KEY` 与非空 `IOSBK_SECRET_KEY_FILE` **只能选择一个** ，同时配置会启动失败；空值视为未配置。密钥必须是标准 Base64 编码的恰 32 个随机字节。
- 自行填写的环境密钥或密钥文件配置无效时，程序报错，不自动回退。文件路径是容器内绝对路径；外部文件需要挂载，不能只填写宿主机路径。自行指定的密钥不会自动复制到默认文件。
- 两者都未设置时读取 `/configs/secret_key`。该文件也不存在且没有 `secrets.enc` 时才生成；已有密文缺少原密钥，或任意已保存秘密无法解密时，启动失败并保留文件。
- 自行指定密钥时，程序不会改用默认 `secret_key`；更换密钥的保存位置时必须使用**同一把原密钥** ，不能通过换成另一把随机密钥来更新密钥。

需要将主密钥与配置目录分开保存时，先准备包含**原密钥** 的受保护宿主机文件，再将以下条目合并到现有服务，不替换完整 Compose。把示例宿主路径换成实际文件；新实例也可由高级管理员事先提供符合格式的随机密钥。

```yaml
services:
  iosbackup:
    environment:
      IOSBK_SECRET_KEY: ""
      IOSBK_SECRET_KEY_FILE: "/run/secrets/iosbackup-secret-key"
    volumes:
      - /absolute/protected/path/secret_key:/run/secrets/iosbackup-secret-key:ro
```

保持文件仅管理员可读。等活动任务结束，备份原配置，核对 Compose 与 override 文件没有冲突，然后重建容器；确认原秘密可读后才继续使用。外部密钥要单独备份，不能只复制 `/configs`。生成密码、密钥、认证/CSRF 文件和首次日志都不应进入 Git、镜像构建上下文或公开问题报告。

### 设备信任（可选，默认关闭）

设备信任让同一个浏览器保持登录状态，不必每次打开控制台都重新输入 24 位密码。它是可选能力：`IOSBK_TRUST_DEVICE_ENABLED=false`（默认值）时，服务端不会读写受信设备文件，也不会下发设备 cookie，认证行为与早期版本完全一致。

```yaml
    environment:
      IOSBK_TRUST_DEVICE_ENABLED: "true"   # 可选，开启该能力
      IOSBK_TRUST_DEVICE_DAYS: "90"        # 可选，1–365，默认 90
```

开启后，密码登录成功时会额外为该浏览器签发长期设备凭据（`iosbk_device` cookie，`HttpOnly` + `SameSite=Lax`），默认 90 天有效（`IOSBK_TRUST_DEVICE_DAYS`，`1`–`365`）并按“最后使用时间”滑动续期：浏览器凭设备凭据重新访问时，服务端有效期、浏览器 cookie 以及 12 小时内存会话会同步刷新。配置文件中只保存绑定到当前管理员密码的 HMAC-SHA256 摘要。

- `IOSBK_TRUST_DEVICE_DAYS` 控制有效期，取值 `1`–`365` 天；关闭该功能请设 `IOSBK_TRUST_DEVICE_ENABLED=false`，恢复为每次都需要密码登录。
- 主动“退出登录”会同时撤销当前浏览器的设备信任并清除 cookie，退出后刷新页面不会自动登录。
- 更换或轮换管理员密码并重启后，先前签发的所有受信设备会自动全部失效。
- 手动撤销其他设备的凭据：停止容器后删除 `data/configs/trusted_devices.json`，再启动；所有设备都需要重新输入密码。
- 该文件损坏时应用不会拒绝启动，而是按“无受信设备”处理并记录 `event=auth.devices_load_failed`；重新登录即可覆盖。
- cookie 的 `Secure` 属性按请求协议决定：通过 HTTP（局域网或 VPN 内直连）访问时不下发 `Secure`，否则浏览器不会回传该 cookie，导致设备信任无法生效（仍可正常输密码登录）。
- 浏览器按主机名/IP 而非端口隔离 cookie（RFC 6265）。若同一台 NAS 主机的其他端口运行着不完全受信任的 HTTP 服务，明文 HTTP 下的 `iosbk_device` cookie 也会随请求发往同主机其他端口；多服务混跑环境建议配合独立域名与 HTTPS 反向代理。
- 设备信任不依赖浏览器自带的密码管理器（非 HTTPS 源会屏蔽密码保存与填充），两者互不影响。

## 每台设备的设置

在设备的“备份设置”中调整，完整任务示例见[自动备份](scheduling.zh-CN.md)。

| 字段 | 新设备默认值 | 含义 |
|---|---|---|
| `start_time / end_time` | `18:00 / 06:00` | 部署时区 HH:mm；可跨午夜。 |
| `backup_interval` | `24` | 最小间隔，单位小时；1–720。UI 提供 6/12/24/48 小时。 |
| `min_battery_level` | `20` | 0–100；手动备份也会检查电量/充电条件。 |
| `only_when_charging` | `true` | 仅在充电时开始备份。 |
| `auto_backup_enabled` | `false` | 保存后由后续调度检查决定是否启动，不是立即执行按钮。 |
| `backup_directory` | `/backups` | 默认是备份根目录；填写容器路径，不能使用宿主机路径或逃出根目录。 |
| `network_address` | `空 / empty` | 可选设备 IP 字面量，不接受域名和回环等特殊地址。 |
| `history` | `enabled: true, count: 2` | 每设备历史备份保留策略；新设备默认开启并保留最近 2 份正常备份（已有设备保持原有设置）。 |
| `restore_enabled` | `false` | 独立的每设备整机恢复许可；常规备份保持关闭。 |

`udid`、`name`、`device_type` 为设备身份/展示信息；`last_backup`、`last_backup_connection` 为最近成功记录；`removed_at` 记录移除状态。它们不应作为调度开关手动修改。重新添加已移除设备后，原有自动计划可能继续执行。

## 持久化路径

下列宿主机路径相对于 Compose 部署目录；自定义挂载以实际配置为准。迁移时参见[实例备份与恢复](instance-recovery.zh-CN.md)。

| 宿主机 | 容器内 | 用途 |
|---|---|---|
| `data/backups/` | `/backups` | 各设备备份集（从未开启历史时位于 `<UDID>/`；新设备默认开启历史，存放在 `.iosbackup-history/v1/<UDID>/`；开启后又关闭则可写当前集位于 `.iosbackup-history/v1/<UDID>/work/`）。 |
| `data/configs/backup_configs.json` | `/configs/backup_configs.json` | 设备设置和最近成功时间；版本化 JSON，勿在运行时手改。 |
| `data/configs/notification_configs.json` | `/configs/notification_configs.json` | 通知渠道、规则及模板；秘密另存。 |
| `data/configs/secrets.enc` | `/configs/secrets.enc` | 加密保存备份密码及通知秘密，需要原主密钥。 |
| `data/configs/admin_password` | `/configs/admin_password` | 首次自动生成的管理员明文密码，0600；显式自定义来源可能位于其他路径。 |
| `data/configs/auth_credentials.json` | `/configs/auth_credentials.json` | 默认认证摘要，不能从摘要还原密码。 |
| `data/configs/trusted_devices.json` | `/configs/trusted_devices.json` | 绑定管理员密码的设备信任摘要与最后使用时间，0600；删除该文件即可撤销全部受信设备。 |
| `data/configs/secret_key` | `/configs/secret_key` | 默认自动生成并复用的主密钥，0600；与 secrets.enc 一起备份。显式外部来源另行备份。 |
| `data/configs/csrf_secret.json` | `/configs/csrf_secret.json` | 状态修改请求的 CSRF 秘密。 |
| `data/lockdown/` | `/var/lib/lockdown` | 设备信任/配对记录，含敏感材料；内置 `usbmuxd` 保留宿主机既有目录权限与 ACL（不会放宽为 `02775`，也不会自动收紧历史已放宽的目录或尚未重写的旧 `.plist` 文件），新建/更新的 `.plist` 以 `0600` 原子写入（新文件的 `0600` 模式会通过 ACL mask 屏蔽具名 POSIX ACL 条目）。不要用清空来常规排错。 |
| `compose.yaml` | `无 / none` | 镜像、进程参数和挂载配置；与数据目录一起备份；额外使用的 Compose 配置文件也需保存。 |

临时目录 `/tmp` 和 `/var/run` 由 Compose 挂载为内存文件系统，不是备份位置。应用日志写到标准输出；当前无公开的日志下载 API。

需要定位无活动超时和错误码时，继续阅读[状态与错误参考](states.zh-CN.md)；需要修改密码时，见[安装与管理员访问](installation.zh-CN.md)及[备份加密](encryption.zh-CN.md)。
