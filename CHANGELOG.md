# Changelog

This project follows Semantic Versioning. Release dates and source metadata are frozen in [`release/manifest.env`](release/manifest.env); this file does not duplicate the current release date.

## v1.6.1

### English

**v1.6.1 — Crash-safe & resumable history saving, dark mode, faster Wi-Fi backups, default-on Remote USB Connector, and reliability fixes**

- **Crash-safe, resumable history saving (no more lost transfers on restart)**:
  - After your iPhone or iPad finishes transferring files, saving that transfer into backup history now **survives container restarts, reboots, and power loss** instead of discarding the finished transfer on startup. Once the server comes back up, saving resumes automatically in the background without needing your device again.
  - You can pause or retry history saving at any time while following live progress directly in the Web UI, and conflicting backups, deletions, or retention edits are safely blocked until saving finishes.
  - If a disk fills up, hits an I/O error, or encounters an unsupported cross-filesystem mount during save, existing history points stay protected and the UI offers a safe confirmation flow to discard only the damaged unfinished copy.
  - Also fixes startup auto-resume stalls, restores auto-resume after re-adding a removed device, and ensures `docker stop` exits immediately even while Web UI tabs are open (no more 10-second shutdown timeout).
- **Web UI dark mode and live progress in Onboarding Step 4**:
  - Adds system-aware dark mode with a manual switcher (light / dark / follow system), flash-free page loading, cross-tab sync, and high-contrast styling for QR codes and dialogs.
  - Onboarding Step 4 now shows live backup progress directly inside the setup wizard, avoids repeated unlock/trust prompts, and supports switching languages on the fly.
- **Remote USB Connector graduated to Core and enabled by default**:
  - The Remote USB Connector (`iosbk-connector`) is now a core feature and **works out of the box** (`IOSBK_CONNECTOR_ENABLED=true` by default), so users on VMs, rack NAS boxes, or headless servers can pair iPhones and iPads from a desktop computer without adding extra environment variables first.
  - Set `IOSBK_CONNECTOR_ENABLED=false` explicitly if you prefer to keep connector endpoints turned off; bilingual manuals for Linux, macOS, and Windows (x64) have been updated accordingly.
- **Fix unencrypted backups failing at the final history-save step**:
  - Fixes an issue introduced in `v1.6.0` where unencrypted iOS devices finished transferring files but failed when saving into history (`invalid backup store metadata`).
  - Startup now automatically cleans up affected unencrypted device metadata left behind by `v1.6.0`; if you recently hit this error on `v1.6.0` and have not restarted yet, check the upgrade notes below first to keep the completed transfer.
- **Faster Wi-Fi backups, updated device libraries, and clearer failure diagnostics**:
  - Removes the fixed 128 KiB TCP buffer cap in the underlying Linux device networking layer so the kernel can auto-tune receive windows, improving Wi-Fi backup throughput and stability.
  - Upgrades `libimobiledevice` with tighter backup client error checks and cleanup, plus an opt-in `IOSBK_BACKUP_DIAG=1` mode for privacy-safe staged handshake diagnostics when troubleshooting tricky connections.
  - Even under the default `LOG_LEVEL=WARN`, failed backups now log a sanitized summary with exit code, phase, and recognized device errors (such as low device storage `ErrorCode 208` or password mismatch `ErrorCode 207`) without leaking device file paths.
  - Detects when `/var/run/usbmuxd` is already mounted or held by the host so the bundled `usbmuxd2` stops crashing in a 60-second retry loop, surfaces a clear USB-occupied status, and keeps Wi-Fi backups working normally.
- **Release automation**: Bumps `softprops/action-gh-release` to `3.0.6` and includes `theme.test.js` in `release.yml`.

### Upgrade notes

- Existing healthy backup stores, pairing records, and configuration files remain compatible with `v1.6.0`; affected `v1.6.0` unencrypted device metadata is repaired automatically on startup.
- **Keeping failed `v1.6.0` transfers**: If an unencrypted backup already finished transferring files on `v1.6.0` and failed only during history save (`invalid backup store metadata`), follow [Operations — Before restarting or upgrading after a v1.6.0 history failure](docs/OPERATIONS.md#before-restarting-or-upgrading-after-a-v160-history-failure) to copy `work/<tx-id>/<UDID>/` outside the backup root **before** restarting or upgrading.
- **Do not downgrade while a history save is in progress or paused**: After upgrading to `v1.6.1`, wait for any in-progress or paused background history save to finish before downgrading—versions `<= v1.6.0` delete unfinished history-save directories on startup.
- **Remote USB Connector is now on by default**: `IOSBK_CONNECTOR_ENABLED` now defaults to `true`. Set `IOSBK_CONNECTOR_ENABLED=false` explicitly if you want to disable it.
- Existing Docker Compose deployments upgrade with `docker compose pull` and `docker compose up -d`; Synology DSM 7.2+ users can upgrade in place with the `v1.6.1` offline `.spk` package.

### Validation / 验证

- Full CI and release pre-checks passed on Go `1.27.5` (`go vet`, `gofmt`, `gencodes -check`, zero external Go module dependencies, full `go test -count=1 ./...` across all 13 packages, `-race` regression suite, all 19 frontend Node test suites, licensing, public repository, sensitive-content, and release manifest checks).
- Verified end-to-end on `linux/amd64` Docker with real paired devices across three OS versions (`iOS 18.7.9` unencrypted backup & history save, `iOS 26.7.1` encrypted backup & live password rotation, `iPadOS 27.3` USB & Wi-Fi backups), plus restart/crash/disk-full history-save recovery, dark mode & Onboarding Step 4 UI verification, and immediate `docker stop` shutdown with active Web UI connections.

### 中文

**v1.6.1 — 历史备份保存不怕中断或重启、暗黑模式、Wi-Fi 备份提速、默认开启远程 USB 连接器与多项稳定性修复**

- **历史备份保存不怕中断、重启或断电（告别重启后白传重来）**：
  - 手机把备份文件传完后，系统在后台整理保存为历史版本的过程中，**不再因容器重启、系统更新或意外断电而丢弃刚传完的备份**；服务重新启动后会自动接着把整理做完，不需要再连手机重传一遍。
  - 整理期间可以随时暂停或重试，网页顶部会简洁展示实时进度；在整理完成前会自动拦截冲突的备份、删除和保留策略修改，避免破坏数据。
  - 如果整理时遇到磁盘写满、读写报错或不支持的跨文件系统挂载，已有历史备份会受到保护，界面会清晰提示异常，并提供安全的确认步骤只丢弃受损的未完成副本。
  - 同时修复了重启自动续接偶发卡死、重新恢复已移除设备后未自动续接整理，以及开着网页时执行 `docker stop` 需要卡满 10 秒超时才退出的问题。
- **Web 界面暗黑模式与首次向导实时进度**：
  - 新增暗黑模式，默认跟随系统深浅色自动切换，也可随时手动选择浅色 / 深色 / 跟随系统；加载无白屏闪烁、支持多标签页同步，并优化了二维码与弹窗对比度。
  - 首次配置向导第 4 步现直接显示实时备份进度，合并去重锁屏与信任授权提示，并支持随时切换中英文。
- **远程 USB 连接器转为正式核心功能并默认开启**：
  - 远程 USB 连接器（`iosbk-connector`）已毕业为正式核心功能并**默认开箱即用**（`IOSBK_CONNECTOR_ENABLED` 默认改为 `true`），虚拟机、机柜 NAS 或无 USB 接口的服务器无需再先改环境变量，即可直接用电脑远程帮手机完成配对。
  - 如不需要该功能，可在环境变量中显式配置 `IOSBK_CONNECTOR_ENABLED=false` 关闭；同步更新了 Linux、macOS 与 Windows（x64）中英文手册。
- **修复未加密设备传完备份却保存历史失败的问题**：
  - 修复部分未开启加密的 iOS 设备在 `v1.6.0` 上文件已传完，但最后一步保存历史版本报 `invalid backup store metadata` 失败的问题。
  - 升级后启动会自动清理 `v1.6.0` 遗留的异常加密标记，无需手动重新配对；如果在 `v1.6.0` 上刚刚遇到该报错且尚未重启，请先按下方「升级须知」保留已传完的副本。
- **Wi-Fi 备份提速、底层设备库升级与更直观的报错排查**：
  - 解除底层网络库对 Linux TCP 缓冲区的固定 128 KiB 上限，交由内核自动调优，改善局域网 Wi-Fi 备份传输速率与稳定性。
  - 升级底层 `libimobiledevice` 并完善备份客户端错误检查与连接清理；排查复杂连机问题时，可按需开启 `IOSBK_BACKUP_DIAG=1` 输出不含个人文件信息的分阶段握手诊断。
  - 在默认 `LOG_LEVEL=WARN` 日志级别下，备份失败也会直接记录脱敏后的原因摘要（含退出码、阶段与设备报错，如手机空间不足 `ErrorCode 208` 或密码错误 `ErrorCode 207`），无需专门开 `DEBUG` 即可快速排查，且不泄露文件路径。
  - 自动检测宿主机是否已挂载或占用 `/var/run/usbmuxd`，避免内置 `usbmuxd2` 每 60 秒反复崩溃重启，在界面与日志中给出明确提示，同时保证 Wi-Fi 备份不受影响继续可用。
- **发布流水线更新**：将 `softprops/action-gh-release` 升级至 `3.0.6`，并在 `release.yml` 中同步纳入 `theme.test.js`。

### 升级须知

- 正常状态下的历史备份库、配对记录与配置文件与 `v1.6.0` 保持兼容；升级启动后会自动清理 `v1.6.0` 遗留的未加密设备异常元数据。
- **如何保留 `v1.6.0` 传完但保存失败的备份**：如果未加密设备在 `v1.6.0` 上已传完文件、仅在保存历史时报 `invalid backup store metadata`，请务必在**重启或升级前**先按[操作手册：v1.6.0 历史保存失败后，重启或升级前的操作](docs/OPERATIONS.zh-CN.md#v160-历史保存失败后重启或升级前的操作)将 `work/<事务 ID>/<设备 ID>/` 复制到备份目录之外保存。
- **历史备份仍在整理中时不要降级**：升级到 `v1.6.1` 后，如果界面提示有历史备份正在后台整理或处于暂停待继续状态，请先等它整理完成再降级；`<= v1.6.0` 版本启动时会直接清理未整理完成的临时目录。
- **远程 USB 连接器现已默认开启**：`IOSBK_CONNECTOR_ENABLED` 默认值已改为 `true`；如需关闭，请显式配置 `IOSBK_CONNECTOR_ENABLED=false`。
- 已有 Docker Compose 部署继续执行 `docker compose pull` 与 `docker compose up -d` 升级；群晖 DSM 7.2+ 用户可直接使用 `v1.6.1` 离线 `.spk` 套件覆盖升级。

**Related / 关联**: [#56](https://github.com/razeencheng/iosbackup/pull/56), [#59](https://github.com/razeencheng/iosbackup/pull/59), [#61](https://github.com/razeencheng/iosbackup/pull/61), [#64](https://github.com/razeencheng/iosbackup/pull/64), [#65](https://github.com/razeencheng/iosbackup/pull/65), [#68](https://github.com/razeencheng/iosbackup/pull/68), [#69](https://github.com/razeencheng/iosbackup/pull/69), [#70](https://github.com/razeencheng/iosbackup/pull/70), [#72](https://github.com/razeencheng/iosbackup/pull/72), [#76](https://github.com/razeencheng/iosbackup/pull/76), [#78](https://github.com/razeencheng/iosbackup/pull/78).

**Full changelog / 完整变更**: https://github.com/razeencheng/iosbackup/compare/v1.6.0...v1.6.1

## v1.6.0

### English

**v1.6.0 — Remote USB Connector, iOS Shortcuts triggers, trusted devices, unified UI, and backup reliability improvements**

- **Remote USB Connector (`iosbk-connector`, experimental)**: Designed for hosts without USB ports or where plugging in a phone is inconvenient (such as VMs, rack-mounted NAS, or headless servers). Connect your iPhone or iPad to a desktop Mac, Windows, or Linux computer to pair over a secure one-time-code tunnel and enable Wi-Fi Sync automatically without plugging the device into the NAS. Includes 5-platform release binaries and SHA-256 verified install scripts (`install.sh` / `install.ps1`).
- **iOS Shortcuts trigger and status hooks (`/shortcuts`, `/hooks/backup`, `/hooks/status`)**: Generate a dedicated high-entropy bearer/query token with per-device hashed IDs, scannable QR codes, a mobile-friendly HTML confirmation page with live language switching, and localized JSON or plain-text status reporting (including failed/stopped/locked backup diagnostics).
- **Opt-in trusted-device sign-in**: Add `IOSBK_TRUST_DEVICE_ENABLED` (default `false`) and `IOSBK_TRUST_DEVICE_DAYS` (default `90`, max `365`) to issue an `HttpOnly` password-bound device cookie (`iosbk_device`) that silently renews expired sessions and revokes immediately on `/logout` or administrator password rotation. Also compare administrator password digests in constant time.
- **Unified UI design system, motion polish, and relative timestamps**: Standardize typography, surfaces, modals, drawers, subpage navigation, and top-right gear menu across the console, login, onboarding, notifications, and shortcuts pages; add reduced-motion handling, interactive term hints, and live-relocalizing relative last-backup timestamps.
- **Backup, history, and index reliability**:
  - Enable backup history by default for newly discovered devices while skipping empty-directory migration and cleanly reporting empty active history without false `api.busy` or `400` errors.
  - Surface clear encrypted-backup password errors instead of raw `exit status 49`, keep CSV file rows out of error diagnostics, and classify `-256` authorization-wait aborts as `device_locked`.
  - Automatically retry cancelled backup-index scans with a bounded retry budget, close finishing-window rerun gaps, and wake indexing after encryption operations complete.
  - Isolate remote USB connector routing from local `usbmuxd` recovery, trigger remote pairing when a Wi-Fi-online device connects through a remote USB connector, and fix removed-device archived history browsing and `/notifications` rule chip XSS hardening.
- **Toolchain, CI, and documentation**: Upgrade Go toolchain and builder image to `1.27.5`, refresh pinned GitHub Actions SHAs, wire all frontend JS test suites and `gencodes -check` into `release.yml` and `scripts/run_tests.sh`, and sync bilingual manuals and `THIRD_PARTY_NOTICES.md`.

### Upgrade notes

- Persistent directory layout, pairing records, and existing backup formats remain compatible with v1.5.7; no manual data migration is required.
- Existing Docker Compose deployments upgrade as usual with `docker compose pull` and `docker compose up -d`; Synology DSM 7.2+ users can upgrade in place with the `v1.6.0` offline `.spk` package.
- Trusted-device sign-in is **disabled by default**; set `IOSBK_TRUST_DEVICE_ENABLED=true` explicitly to opt in.
- The experimental Remote USB Connector is disabled by default. To enable it in Docker Compose, set `IOSBK_CONNECTOR_ENABLED: "true"` under the service's `environment` and recreate the container.
- Newly discovered devices now enable backup history automatically; existing devices keep their saved backup configuration unchanged.

### Validation / 验证

- Complete CI and release pre-checks passed on Go `1.27.5` (`go vet`, `gofmt`, `gencodes -check`, zero external Go module dependencies, full `go test -race -count=1 ./...` across all 13 packages, all 18 Node frontend test suites / 192 assertions, licensing, public repository, sensitive-content, and release workflow contract checks).
- Verified end-to-end on ARM64 Linux (`linux/arm64`) with real paired iPhones: trusted-device login/renewal/revocation, `iosbk-connector` WebSocket tunnel and session-bound disconnect, iOS Shortcuts trigger and localized status reporting against a live Wi-Fi backup run, encrypted backup overview and empty active history state, and read-only Chromium UI verification across desktop and `375px` mobile viewports with zero console or network errors.

### 中文

**v1.6.0 — 远程 USB 连接器、iOS 快捷指令触发、可选浏览器信任、统一界面设计及备份可靠性改进**

- **远程 USB 连接器（`iosbk-connector`，实验性）**：适用于无 USB 接口或不方便插拔 USB 的部署环境（如虚拟机、机柜 NAS 或无头服务器）。只需把 iPhone/iPad 插在日常电脑（macOS / Windows / Linux）上，即可通过一次性配对码建立安全隧道，远程完成配对并自动开启 Wi-Fi 同步，无需将手机插到 NAS。随版本提供 5 平台客户端及经过 SHA-256 校验的一键安装脚本（`install.sh` / `install.ps1`）。
- **iOS 快捷指令触发与状态查询（`/shortcuts`、`/hooks/backup`、`/hooks/status`）**：提供独立高熵令牌、按设备哈希生成的专属链接与二维码、支持中英文即时切换的移动端确认页，以及本地化 JSON / 纯文本状态反馈（完整呈现失败、停止与锁屏等终端状态）。
- **可选的浏览器设备信任**：新增 `IOSBK_TRUST_DEVICE_ENABLED`（默认关闭 `false`）与 `IOSBK_TRUST_DEVICE_DAYS`（默认 `90`，上限 `365`），开启后签发与管理员密码绑定的 `HttpOnly` 设备令牌（`iosbk_device`），支持会话过期静默续签并在 `/logout` 或修改密码后立即失效；同时将管理员密码摘要校验改为常量时间比较。
- **统一界面设计体系、动效优化与相对时间展示**：统一主控制台、登录、引导、通知与快捷指令页面的设计规范、弹窗/抽屉交互与右上角设置菜单；支持系统减弱动态效果（`prefers-reduced-motion`）、术语提示以及随语言实时更新的“上次备份距今时间”。
- **备份、历史记录与索引可靠性增强**：
  - 新接入设备默认开启备份历史保留；修复空目录误迁移出 0 B 占位点以及无历史备份时误报 `api.busy` / `400` 的问题。
  - 加密备份密码缺失或错误时给出明确诊断而非原始 `exit status 49`；防止 CSV 文件清单行渗入失败诊断信息；准确将授权等待阶段的 `-256` 中断识别为 `device_locked`。
  - 被取消的备份索引扫描支持带上限的自动重试，补齐收尾窗口竞争并支持加密操作结束后自动唤醒索引。
  - 区分远程 USB 连接与 Wi-Fi 连接路由，避免本地 `usbmuxd` 恢复误伤远程 USB 备份，支持 Wi-Fi 在线设备切换远程 USB 时触发配对；修复已移除设备历史归档的文件浏览报错及通知页规则开关的 XSS 隐患。
- **工具链、CI 与文档同步**：将 Go 工具链及构建基础镜像升级至 `1.27.5`，更新固定的 GitHub Actions 提交哈希，将全部前端 JS 测试套件与 `gencodes -check` 纳入发布流水线及测试脚本，并同步中英文手册与 `THIRD_PARTY_NOTICES.md`。

### 升级须知

- 持久化目录结构、配对记录与现有备份格式与 v1.5.7 完全兼容，无需数据迁移。
- 已有 Docker Compose 部署继续执行 `docker compose pull` 与 `docker compose up -d` 升级；群晖 DSM 7.2+ 用户可直接使用 `v1.6.0` 离线 `.spk` 套件覆盖升级。
- 浏览器设备信任**默认关闭**，需显式设置 `IOSBK_TRUST_DEVICE_ENABLED=true` 启用。
- 远程 USB 连接器为实验功能，默认关闭。Docker Compose 用户可在服务的 `environment` 中设置 `IOSBK_CONNECTOR_ENABLED: "true"`，然后重建容器以开启。
- 新发现的设备将默认开启备份历史保留，已有设备保持原有配置不变。

**Related / 关联**: [#36](https://github.com/razeencheng/iosbackup/pull/36), [#37](https://github.com/razeencheng/iosbackup/pull/37), [#39](https://github.com/razeencheng/iosbackup/pull/39), [#40](https://github.com/razeencheng/iosbackup/pull/40), [#41](https://github.com/razeencheng/iosbackup/pull/41), [#42](https://github.com/razeencheng/iosbackup/pull/42), [#43](https://github.com/razeencheng/iosbackup/pull/43), [#44](https://github.com/razeencheng/iosbackup/pull/44), [#45](https://github.com/razeencheng/iosbackup/pull/45), [#46](https://github.com/razeencheng/iosbackup/pull/46), [#47](https://github.com/razeencheng/iosbackup/pull/47), [#52](https://github.com/razeencheng/iosbackup/pull/52), [#53](https://github.com/razeencheng/iosbackup/pull/53).

**Full changelog / 完整变更**: https://github.com/razeencheng/iosbackup/compare/v1.5.7...v1.6.0

## v1.5.7

### English

**v1.5.7 — Offline Synology DSM 7.2+ .spk packages and toolchain security updates**

- **Publish self-contained offline Synology DSM 7.2+ `.spk` packages**: After dual-registry Cosign signing and SBOM attestation verification, the release workflow bundles the digest-verified `linux/amd64` and `linux/arm64` images into `iosbackup-synology-x86_64.spk` and `iosbackup-synology-armv8.spk` alongside `iosbackup-synology-spk-sha256sums.txt` on GitHub Releases. Synology NAS users can install via **Package Center → Manual Install** without outbound access to `ghcr.io` or Docker Hub.
- **Three-step interactive DSM install and upgrade wizard**: Configure the shared folder (with `/volumeX` detection and free-space display), backup and config subdirectories, Web port, optional reverse-proxy external URL (`pkgwizard_external_url`), administrator password, timezone, log level, minimum free space, heavy-job concurrency, plist parsing limit, private webhook CIDRs, and experimental operations. Upgrades can retain the existing administrator password and recreate the container in place; uninstalling never deletes user shared folders.
- **Manual `.spk` workflow and local Make targets**: Add the manual `synology-spk.yml` workflow and `make spk` / `make spk-all` / `make spk-online` targets using a standard-library-only registry fetcher with per-layer SHA-256 verification and no local Docker daemon requirement.
- **Toolchain and documentation updates**: Upgrade the Go toolchain and builder image to `1.27.4`, update pinned GitHub Actions commit SHAs in the release workflow, and refresh bilingual READMEs, screenshots, and Synology manuals.

### Upgrade notes

- Runtime behavior, persistent directory layout, pairing records, and backup formats remain compatible with v1.5.6; no data migration is required.
- Existing Docker Compose deployments upgrade as usual with `docker compose pull` and `docker compose up -d`.
- Synology users already running a manual Compose project can keep using it, or stop the manual project first and point Step 1 of the `.spk` wizard at the existing shared folder and subdirectories so two privileged host-network containers do not contend for the same port and USB bus.

### Validation / 验证

- Complete CI suite passed on Go `1.27.4` (unit tests, race detector, `govulncheck`, licensing, supply-chain and release workflow contract checks, and website build checks).
- Verified offline `.spk` archive layout (`INFO` header ordering, `preload-image` tar structure, ExtJS wizard JSON/regex escaping, `postinst` compose and DSM `ui/config` rendering, custom port and reverse-proxy URL handling, and password retention across upgrades) on DSM 7.2+ Container Manager as well as automated lifecycle tests.

### 中文

**v1.5.7 — 群晖 DSM 7.2+ 离线 .spk 套件发布与工具链安全基线升级**

- **新增群晖 DSM 7.2+ 离线 `.spk` 安装包发布**：发布流程在完成双仓库镜像签名与供应链证明校验后，按已校验的平台 manifest 摘要（`linux/amd64` 与 `linux/arm64`）将镜像直接内嵌封装为 `iosbackup-synology-x86_64.spk`、`iosbackup-synology-armv8.spk` 及 `iosbackup-synology-spk-sha256sums.txt`，随 GitHub Release 一并发布。群晖 NAS 在“套件中心 → 手动安装”上传对应架构 `.spk` 即可离线完成导入与部署，全程无需 NAS 联网访问 `ghcr.io` 或 Docker Hub。
- **三步交互式安装与升级向导**：支持在向导中直接配置共享文件夹名称（自动探测 `/volumeX` 挂载卷及可用空间）、备份与配置子目录、Web 端口、反向代理外部访问地址（`pkgwizard_external_url`）、管理员密码、时区、日志级别、最低预留空间、最大并发备份数、plist 解析上限、内网 Webhook CIDR 及实验性操作开关；升级时支持保留现有管理员密码并自动重建容器生效，卸载时绝不删除用户共享文件夹。
- **手动 `.spk` 打包工作流与本地构建目标**：新增 `synology-spk.yml` 手动工作流及 `make spk` / `make spk-all` / `make spk-online` 构建目标，仅依赖 Go 标准库拉取镜像并逐层校验 SHA-256 摘要，无需本机运行 Docker 守护进程。
- **工具链与文档维护**：将 Go 工具链及构建基础镜像升级至 `1.27.4`，同步更新发布工作流固定的 GitHub Actions 提交哈希，并完善中英文 README、截图与群晖安装手册。

### 升级须知

- 应用运行时行为、持久化目录结构、配对记录及备份格式与 v1.5.6 完全兼容，无需数据迁移。
- 已有 Docker Compose 部署继续执行 `docker compose pull` 与 `docker compose up -d` 升级。
- 已在群晖通过手动 Compose 运行的用户可继续沿用现有方式；若改用 `.spk` 套件，请先停用原有手动 Compose 项目，并在安装向导第 1 步填写原有共享文件夹与子目录以复用既有数据，避免两个特权 `host` 网络容器同时占用端口与 USB 总线。

**Related / 关联**: [#31](https://github.com/razeencheng/iosbackup/pull/31), [#32](https://github.com/razeencheng/iosbackup/pull/32), [#33](https://github.com/razeencheng/iosbackup/pull/33).

**Full changelog / 完整变更**: https://github.com/razeencheng/iosbackup/compare/v1.5.6...v1.5.7

## v1.5.6

### 中文

**v1.5.6 — 修复大文件历史导入与 CSV 清单完整性**

- 修复 v1.5.5 导入已有备份时，超过 8 MiB 的元数据可能导致存储准备失败、后续备份无法启动的问题。复制、历史保存和 TAR 导出改用流式 SHA-256，不再受 plist 解析大小限制。
- 新增 `IOSBK_PLIST_MAX_MIB`，默认 `64`，接受 `1–256` 的整数，限制检查和浏览时单个 plist 的输入及转换输出。超过上限的备份仍可保存为可导出的待确认历史点，不参与增量基线选择。
- 改善失败提示：显示发生问题的 plist 文件名和本次使用的上限；历史导入失败时标明“导入已有备份”阶段，并区分权限不足、只读挂载和空间不足。保留已有未完成策略，支持重试存储准备。
- 修复在线 CSV 清单中的长记录可能被遗漏的问题。单条记录支持到 1 MiB，超过上限时明确报错；下载已开始时中断传输，让客户端识别下载不完整。
- 同步中英文界面提示和配置、历史备份、浏览文档，沿用现有配置和备份格式。

### 升级须知

- 已在 v1.5.5 遇到存储准备失败的设备，升级到 v1.5.6 后，在“设备设置 → 备份保留策略”点击“重试存储准备”。不需要删除原备份或重新开启策略。
- 通常无需新增配置。若需要解析超过 64 MiB 的 plist，可在 Compose 的 `environment` 中设置 `IOSBK_PLIST_MAX_MIB: "128"` 并重建容器。该值仅控制 plist 解析，不是整份备份或 TAR 导出的大小限制；调高上限可能增加解析内存占用。
- 待确认历史点可保留和导出，但不能作为正常增量基线。检查通过及导出哈希一致不代表已验证整机恢复成功。

### English

**v1.5.6 — Fix large-metadata history imports and CSV list completeness**

- Fix a v1.5.5 failure where metadata larger than 8 MiB could leave an existing-backup import pending and prevent subsequent backups from starting. Copying, history preservation, and TAR export now stream SHA-256 independently of plist parsing limits.
- Add `IOSBK_PLIST_MAX_MIB`, defaulting to `64` and accepting integers from `1–256`. It limits each plist input and converted output during checks and browsing. An over-budget backup can still be preserved and exported as a pending history point, without becoming an incremental baseline.
- Show the failing plist and effective parsing limit. Identify the existing-backup import stage and distinguish permission or read-only storage failures from insufficient space. Preserve pending policy settings so storage preparation can be retried.
- Fix long records being omitted from online CSV file lists. Support individual records up to 1 MiB and report oversized records explicitly. Abort an already-started download so clients can detect an incomplete transfer.
- Update English and Simplified Chinese messages and configuration, history, and browsing documentation. Existing configuration and backup formats remain compatible.

### Upgrade notes

- If storage preparation failed on v1.5.5, upgrade to v1.5.6, then select **Device settings → Backup retention → Retry storage preparation**. Keep the original backup and saved policy settings.
- No new setting is normally required. To parse plists larger than 64 MiB, set `IOSBK_PLIST_MAX_MIB: "128"` under your Compose service's `environment` and recreate the container. This setting limits plist parsing, not the total backup or TAR export size. A higher limit can increase parsing memory use.
- Pending points remain available for preservation and export but cannot serve as normal incremental baselines. Passed checks and matching export hashes do not establish successful whole-device recovery.

### Validation / 验证

- ARM64 test-machine Go suite: 971 top-level cases passed, with conditional skips; all 173 frontend tests passed. The complete race suite passed on macOS; the test machine's 39-bit VMA kernel cannot start ThreadSanitizer.
- Verified 9 MiB and 65 MiB plist imports, the 128 MiB setting, recovery of a persisted v1.5.5 failure, repeated retry without duplicate history points, and preservation across restart.
- A real encrypted history-point export matched all 10,004 source-file SHA-256 hashes. A real unencrypted CSV contained 145,905 data records, matching an independent SQLite count. These checks did not perform a new device backup or whole-device restore.

**Related / 关联**: [#29](https://github.com/razeencheng/iosbackup/issues/29), [#30](https://github.com/razeencheng/iosbackup/pull/30).

**Full changelog / 完整变更**: https://github.com/razeencheng/iosbackup/compare/v1.5.5...v1.5.6

## v1.5.5

### 中文

**v1.5.5 — 历史备份、离线浏览与更完善的备份管理**

本次更新新增历史备份保留、完整导出和离线检查，让备份更容易查看、管理和排查问题，同时完善中英文支持、通知和自动备份控制。

- **保留多个历史备份**：支持按设备开启历史保留，保存最近 N 份正常备份，并固定重要版本。开启后，每次备份使用独立工作副本，失败或停止不会改写已保存的历史备份；空间不足时优先保护已有历史。
- **完整导出备份**：可将选中的历史备份下载为完整 `.tar` 归档，保留原始目录结构和加密状态。补充通过 Finder、Apple Devices 恢复备份的中英文指南。
- **手机离线也能查看备份**：直接读取服务器或 NAS 上的备份概况及未加密文件清单，支持搜索、分页和完整 CSV 清单下载，已保存的索引可跨重启保留。
- **停止备份与暂缓自动计划**：运行中的备份可直接停止，并暂缓该设备的自动备份，避免立即重新启动。暂缓状态跨重启保留，可主动恢复，或在下一次手动备份通过启动检查后解除。
- **备份检查与任务记录**：备份执行成功后自动进行轻量状态检查；未加密备份支持离线文件存在性检查。任务记录支持筛选、分页、详情和日志导出，分别展示执行、检查及历史保存结果。
- **更清晰的控制台**：设备卡片统一为“备份列表 / 任务记录 / 设备设置”，记住展开状态和页签。优化备份进度、等待提示与停止确认，并提供单次强制全量备份入口。
- **完善中英文体验**：统一登录、控制台、引导页及通知设置的翻译。切换语言时保留未保存输入和进行中的操作；通知语言可独立设置，保留已有自定义模板。
- **减少通知干扰**：短暂离线和偶发配对检查失败不再反复推送告警，持续影响自动备份的问题才触发提醒。最终备份通知合并执行、检查和历史保存结果，避免重复通知。
- **支持部署时区**：自动备份窗口、页面时间、通知和应用日志统一使用 `TZ`，默认仍为 `Asia/Shanghai`。界面语言不影响调度。
- **文档与基础维护**：新增双语官网和恢复指南，更新 Go 工具链及构建依赖，完善多架构构建和回归检查。

### 升级须知

- 历史备份默认关闭，开启时默认预填保留 **2 份**，可设置 **1–365 份**。固定备份、旧加密版本等受保护数据另计，实际数量可能超过设置值；独立副本也需要额外存储空间。已有旧加密代不会因升级被自动合并或删除。
- 未开启历史时仍会原地更新当前备份，停止任务可能使当前备份集不完整。
- 修改 `TZ` 后，原有备份窗口的钟点保持不变，按新时区解释，请核对计划。
- 旧通知配置继续默认使用中文。需要英文通知时，请单独设置通知语言；已有自定义模板不会自动翻译。清空相应模板并保存后，可使用所选语言的默认正文。
- 新增的检查和历史异常通知规则，仅在缺失时继承原备份失败规则的渠道；明确关闭的规则保持关闭。
- 加密备份暂不支持离线解密文件清单或逐项文件检查。检查通过不代表已验证整机恢复成功，Finder / Apple Devices 的识别、解密和实际恢复仍需单独验证。

### English

**v1.5.5 — Backup history, offline browsing, and improved backup management**

This release adds backup history, complete exports, and offline checks to make backups easier to inspect, manage, and troubleshoot. It also improves English and Chinese support, notifications, and automatic backup controls.

- **Keep multiple historical backups**: Enable history per device, retain the latest N normal backups, and pin important versions. Each history-enabled backup uses an independent working copy, so a failed or stopped attempt does not overwrite saved history. When space is insufficient, existing protected backups are preserved.
- **Export complete backups**: Download a selected historical backup as a complete `.tar` archive, preserving its original directory structure and encryption state. New English and Chinese guides explain the recovery workflow with Finder and Apple Devices.
- **Inspect backups while the phone is offline**: Read backup summaries and unencrypted file lists directly from your server or NAS. Search and paginate the preview, download the complete saved file list as CSV, and retain saved indexes across restarts.
- **Stop backups and hold automatic scheduling**: Stop an active backup and place automatic backups for that device on hold to prevent an immediate restart. The hold survives application restarts and can be cleared explicitly or when the next manual backup passes its startup checks.
- **Backup checks and task records**: Run a lightweight status check after successful backup execution, with offline file-existence checks available for unencrypted backups. Filter and paginate task records, inspect details, and export logs. Execution, check, and history-saving results are shown separately.
- **A clearer console**: Device cards now organize controls into Backup list, Task records, and Device settings, remembering expanded cards and selected tabs. Progress, waiting states, and stop confirmations are clearer, with an advanced option to request a full backup for a single run.
- **More complete English and Chinese support**: Consistent translations across login, the console, onboarding, and notification settings. Language changes preserve unsaved inputs and ongoing operations. Notification language is configured independently, and existing custom templates are retained.
- **Less notification noise**: Transient disconnections and occasional pairing-check failures no longer produce repeated alerts. Persistent pairing problems that block automatic backups trigger actionable warnings. Final backup notifications combine execution, check, and history-saving results to avoid duplicate messages.
- **Deployment timezone support**: Backup windows, displayed times, notifications, and application logs use the deployment's `TZ`, defaulting to `Asia/Shanghai`. Interface language does not affect scheduling.
- **Documentation and maintenance**: Added a bilingual website and recovery guides, updated the Go toolchain and build dependencies, and expanded multi-architecture build and regression checks.

### Upgrade notes

- Backup history is **off by default**. The retention field starts at **2 backups** and accepts **1–365**. Pinned backups, older encryption generations, and other protected data are retained separately, so the total may exceed the configured count. Independent copies also require additional storage. Existing older encryption generations are not automatically merged or deleted on upgrade.
- With history disabled, backups continue to update the current set in place. Stopping a backup can leave that set incomplete.
- Changing `TZ` preserves the configured clock times and interprets them in the new timezone. Review your backup window after changing it.
- Existing notification configurations continue to default to Chinese. Select the notification language separately to receive English notifications. Existing custom templates are not translated automatically; clear and save the relevant template to use the default text in the selected language.
- New check-attention and history-attention notification rules inherit the existing backup-failure channels only when those rules are missing. Explicitly disabled rules stay disabled.
- Offline decryption of encrypted file lists and per-file checks of encrypted backups are not supported. A passed check does not establish successful whole-device recovery. Finder / Apple Devices recognition, decryption, and actual recovery still require separate validation.

**Full changelog / 完整变更**: https://github.com/razeencheng/iosbackup/compare/v1.5.4...v1.5.5

## v1.5.4

### Fixed

- Accept Cosign's verified SBOM attestation object stream when assembling release evidence, while preserving signature, identity, issuer, and nonempty-output checks. This fixes the validation error that stopped the v1.5.3 workflow before creating its GitHub Release and promoting `latest`.

### Added

- Push the same Linux amd64/arm64 image build to GHCR and Docker Hub, compare the index digests, and sign and verify each registry's index and platform SBOMs.
- Check Docker Hub credentials and public repository visibility before building; promote the newest stable version to `latest` in both registries and verify the digests before marking the GitHub Release as Latest.

### Compatibility

- No application behavior, configuration, pairing records, or backup-format changes; no data migration is required. Wi-Fi backups and encryption remain Core; restore, unpacking, and deletion remain Experimental and disabled by default.
- Keep the existing v1.5.3 source tag unchanged. Cross-registry publication is not atomic; a failed workflow may leave partial results and must be checked before retrying.

中文：修复 Cosign 已验证 SBOM 证明的输出格式误判；同一次双架构构建同步发布到 GHCR 与 Docker Hub，两处均校验摘要、签名及 SBOM，并同步最新正式版的 `latest`。本版本不改变应用功能、配置或备份格式，无需数据迁移；保留原 v1.5.3 源码标签。

## v1.5.3

### Added

- Generate and securely persist instance credentials on first startup, with a simpler Compose configuration and complete English and Chinese user manuals.
- Publish the official multi-architecture GHCR image and GitHub Release with provenance, per-platform SBOMs, and verified keyless signatures; promote the newest stable image to `latest`.

### Fixed

- Detect unhealthy device connection services and recover them with bounded retries while coordinating active device operations.
- Report connection-service health and recovery state consistently in device discovery, the first-use guide, and the main console.

### Compatibility

- Preserve existing instance credentials, pairing records, backup settings, and backup data. Wi-Fi backups and encryption are documented as Core; restore, unpacking, and deletion remain Experimental and disabled by default.

中文：简化首次部署并安全生成实例凭据；完善中英文使用手册；修复设备连接服务异常后的恢复和状态显示。本版本通过 GitHub Release 与 GHCR 发布双架构镜像、来源证明、SBOM 和签名，并将最新正式版同步到 `latest`。已有配置、配对及备份数据保留。

## v1.5.2

Released 2026-09-12.

### Fixed

- Stop manual and automatic backup sessions that exceed phase-specific inactivity limits, even when the device remains visible. Gracefully terminate the process group, release the job, and report `backup_stalled` without changing the last successful backup time.
- Use payload-free mobilebackup2 activity records from the bundled tool; repeated progress output, device heartbeats, and power assertions do not keep a dead session alive. Active transfers have no total-duration deadline.
- Show authorization, sending, receiving, and device-processing phases with the last activity time. Require a success acknowledgement from the current command before recording success.
- Add configurable authorization, transfer inactivity, and preparation limits (defaults: 5, 10, and 30 minutes). Existing configs and backup sets need no migration. This bounds indefinite waits; it does not establish why an individual iOS service stopped responding.

中文：修复手机仍在线时备份无限等待的问题；增加分阶段无活动超时、准确阶段和最后活动时间，正常慢速传输不会仅因总体百分比不变而中止。失败会释放任务并保留最后成功记录，配置与备份数据无需迁移。

## v1.5.1

### Fixed

- Recover previously registered Wi-Fi devices after heartbeat disconnects with a background worker independent of automatic backups and the browser UI.
- Reuse the last successfully registered network address for up to 24 hours in memory, including mDNS-discovered devices with no manual IP, with bounded retry backoff.
- Serialize network registration, use the correct netmuxd socket, and check the actual device registry before reporting IP-test success, including when the helper times out.
- Skip devices that are busy or being removed, and cancel recovery work when the application stops.

### Packaging

- Use the `v1.5.1` version without a prerelease suffix and update the release metadata and installation examples.
- Keep Wi-Fi and encryption classified as Preview. Recovery requires a reachable, paired device; it does not resume an interrupted backup or prevent device sleep and network interruptions.
- Keep the existing configuration and backup formats; no data migration is required.

## v1.5.0-beta.1

### Packaging

- Reorganized the Go source into a balanced `cmd/iosbackup` and `internal/*` package layout without changing the public HTTP/configuration contract.
- Prepared the official `ghcr.io/razeencheng/iosbackup:v1.5.0-beta.1` image definition for Linux `amd64` and `arm64`.
- Added strict release-manifest parsing, a reproducible public-file allowlist, sensitive-content gates, and offline license verification.

### Security and safety

- Kept single-administrator authentication enabled in the Compose example and documented the privileged-container/network boundary.
- Kept restore disabled per device by default and added a strict, default-off global gate for local unpack and backup deletion.
- Preserved CSRF checks, destructive-action confirmations, bounded command output, per-device concurrency guards, and encrypted secret persistence.

### Documentation

- Replaced the legacy monolithic README with paired English/Chinese quick-start, operations, and feature-status guides.
- Classified USB/scheduled/read-only workflows as Core; Wi-Fi and encryption/change-password as Preview; restore/unpack/delete as Experimental.
- Documented health checks, Trust/pairing, persistent volumes, upgrade/rollback, troubleshooting, security reporting, support, privacy, licensing, and trademarks.

## v1.4.1 - 2026-08-10

### Security

- Restricted `test-ip` to safe IP literals and rejected loopback, link-local, multicast, broadcast, and unspecified addresses before dialing.
- Validated all enabled notification channels before persistence and stopped reporting false success for empty or failed test notifications.
- Required release builds to inject commit, build date, and public source URL.

### Fixed

- Cancelled the full command process group and released task locks after the Wi-Fi disconnect grace period.
- Replaced the unreliable device-side `unback` path with a local, atomic export for unencrypted `Manifest.db` backups.

## v1.4.0 - 2026-06-20

- Added Wi-Fi backup, bilingual UI, SSE status updates, backup inspection, and encryption Preview workflows.

## 中文摘要

`v1.5.1` 修复 Wi-Fi 心跳断连后设备长期离线的问题：后台按退避间隔重试注册，支持手动 IP 与已由 mDNS 成功注册的设备，测试 IP 以真实注册结果为准。地址仅在内存中保留最多 24 小时，应用重启后需要重新发现或使用手动 IP。此版本无需迁移配置或备份数据，Wi-Fi 仍属于预览功能。

`v1.5.0-beta.1` 将代码按职责拆分为多个包，增加公开文件、敏感内容和许可证检查，并补充双语文档；功能分级为 Core（USB、定时、只读查看）、Preview（Wi-Fi、加密/改密）、Experimental（恢复、解包、删除，默认关闭）。当前发布日期只由 `release/manifest.env` 冻结，避免多处记录的日期不一致。
