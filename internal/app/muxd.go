package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"iosbackup/internal/i18n"
)

// ---- 常量 ----

const (
	// cmdNetmuxd netmuxd 二进制绝对路径（沿用 cmd* 绝对路径风格）
	cmdNetmuxd = "/usr/local/bin/netmuxd"

	// cmdAddDevice add_device 二进制绝对路径
	cmdAddDevice = "/usr/local/bin/add_device"

	// netmuxdAddr netmuxd 监听地址（注入到 USBMUXD_SOCKET_ADDRESS 的值）
	netmuxdAddr = "127.0.0.1:27015"

	// opensslConfPath OpenSSL3 兼容配置（放宽设备 TLS 弱签名/seclevel）。
	// 仅对网络设备命令注入 OPENSSL_CONF，不设全局 ENV（见 Dockerfile final-prep）。
	opensslConfPath = "/etc/ssl/iosbk-openssl.cnf"

	// 看门狗参数
	watchdogInitDelay = 1 * time.Second
	watchdogMaxDelay  = 60 * time.Second
)

// ---- muxProcess：可监督的子进程抽象（便于测试注入 fake）----

// muxProcess 抽象一个可启动/等待的子进程。*execCmd 已满足该接口。
type muxProcess interface {
	Start() error
	Wait() error
}

// muxProcessEnv 是真实进程和需要检查环境变量的测试进程可选实现的能力。
// 不把它放进 muxProcess 主接口，避免纯监督测试必须关心进程环境。
type muxProcessEnv interface {
	SetEnv([]string)
}

// ---- 超时分级 ----

// cmdKind 命令超时分级
type cmdKind int

const (
	// cmdKindShort 短命令（idevice_id -l、ideviceinfo -k、idevicepair validate/pair）约 12s 超时
	cmdKindShort cmdKind = iota
	// cmdKindMedium 中等命令（idevicebackup2 info/list）：会从设备下载清单，耗时随备份大小增长，
	// 用分钟级有界超时——既容得下大备份/Wi-Fi，又不会真卡死时永久占用。
	cmdKindMedium
	// cmdKindLong 长命令（idevicebackup2 backup/restore/unback）无固定超时，随父 context 取消
	cmdKindLong
)

const (
	shortCmdTimeout  = 12 * time.Second
	mediumCmdTimeout = 5 * time.Minute
)

// ---- CmdRunner 类型：可注入的 exec 抽象 ----

// CmdRunner 是执行外部命令的可注入函数类型。
// ctx 已携带超时/取消语义；name 为二进制路径；args 为参数；env 为完整环境变量切片。
// 返回 stdout+stderr 合并输出和错误。
type cmdRunner func(ctx context.Context, name string, args []string, env []string) ([]byte, error)

// defaultCmdRunner 是生产环境的真实 exec runner。
func defaultCmdRunner(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
	// 短命令同样设 1 MiB 硬上限，避免异常工具输出把 NAS 内存打满。
	output := newTailBuffer(1 << 20)
	err := (defaultStreamCmdRunner{}).Run(ctx, name, args, env, output, output)
	return output.Bytes(), err
}

// ---- muxSocketFor：根据设备连接类型返回 socket 地址 ----

// muxSocketFor 返回该设备应使用的 USBMUXD_SOCKET_ADDRESS。
// Network 设备 → netmuxdAddr；USB 设备 → ""（使用 usbmuxd 默认 socket）。
func muxSocketFor(device *device) string {
	if device.Connection == connectionTypeDesc(connectTypeNetwork) {
		return netmuxdAddr
	}
	return ""
}

// ---- runIdeviceCmd：统一封装，socket 注入 + 超时分级 ----

// netmuxdEnvVars 返回网络设备命令需注入的环境变量：
//   - USBMUXD_SOCKET_ADDRESS → 连 netmuxd（Wi-Fi 路径）
//   - OPENSSL_CONF → 放宽设备 TLS 弱签名/seclevel（仅设备命令注入，非全局 ENV）
func netmuxdEnvVars() []string {
	return []string{
		"USBMUXD_SOCKET_ADDRESS=" + netmuxdAddr,
		"OPENSSL_CONF=" + opensslConfPath,
	}
}

// usbIdeviceEnvVars 返回 USB 通道设备命令需注入的环境变量：
// external 模式显式指向已校验的 IOSBK_EXTERNAL_USBMUXD_SOCKET；local 模式使用默认 socket。
func (app *application) usbIdeviceEnvVars() []string {
	if app != nil && app.effectiveUSBMode() == usbModeExternal && app.runtimeConfig.ExternalUSBMuxdSocket != "" {
		return []string{"USBMUXD_SOCKET_ADDRESS=UNIX:" + app.runtimeConfig.ExternalUSBMuxdSocket}
	}
	return nil
}

// runIdeviceCmd 是所有 idevice* 命令的统一调用入口。
//
//   - ctx：父 context（长命令直接使用；短命令内部追加 timeout）
//   - kind：cmdKindShort / cmdKindLong
//   - device：决定 socket 注入和 -n/-u 参数；可为 nil（用于列表查询）
//   - bin：二进制绝对路径（用 cmd* 常量）
//   - extraArgs：业务参数（不含 -u/-n，由此函数注入）
//
// 网络设备自动注入：
//  1. USBMUXD_SOCKET_ADDRESS=127.0.0.1:27015（env）
//  2. -n 标志（args，放在其他参数前）
//
// 所有设备注入 -u <UDID>（仅当不是 idevice_id -l 列表命令时）。
func (app *application) runIdeviceCmd(ctx context.Context, kind cmdKind, device *device, bin string, extraArgs ...string) ([]byte, error) {
	return app.runIdeviceCmdEnv(ctx, kind, device, nil, bin, extraArgs...)
}

func (app *application) deviceUsesUSBMuxd(d *device) bool {
	if d == nil {
		return true
	}
	if d.remoteConnection || isNetworkConnection(d.Connection) {
		return false
	}
	return true
}

func (app *application) usbMuxBlockError(d *device) error {
	if !app.deviceUsesUSBMuxd(d) {
		return nil
	}
	if app.effectiveUSBMode() == usbModeDisabled {
		return errUSBDisabled
	}
	app.mu.RLock()
	conflict := app.usbMuxConflict
	down := app.usbMuxManaged && !app.usbMuxProcessUp
	app.mu.RUnlock()
	if conflict {
		return errUSBMuxSocketOccupied
	}
	if down {
		return errConnectionUnavailable
	}
	return nil
}

func (app *application) usbMuxBlockedForDevice(d *device) bool {
	return app.usbMuxBlockError(d) != nil
}

// runIdeviceCmdEnv 与 runIdeviceCmd 相同，但额外注入 extraEnv（如 BACKUP_PASSWORD/BACKUP_PASSWORD_NEW）。
// 密码类只走此通道（cmd.Env），绝不进 argv（避免 /proc/<pid>/cmdline 泄漏）。
func (app *application) runIdeviceCmdEnv(ctx context.Context, kind cmdKind, device *device, extraEnv []string, bin string, extraArgs ...string) ([]byte, error) {
	if err := app.usbMuxBlockError(device); err != nil {
		return nil, err
	}
	release, err := app.beginConnectionCommand()
	if err != nil {
		return nil, err
	}
	defer release()
	linked, cancelRoot := context.WithCancel(ctx)
	stopRoot := context.AfterFunc(app.rootCtx, cancelRoot)
	defer cancelRoot()
	defer stopRoot()
	ctx = linked
	cmdCtx, cancel, args, env := app.ideviceCommand(ctx, kind, device, extraEnv, bin, extraArgs)
	if cancel != nil {
		defer cancel()
	}
	runner := app.cmdRunner
	if runner == nil {
		runner = defaultCmdRunner
	}

	return runner(cmdCtx, bin, args, env)
}

func (app *application) ideviceCommand(ctx context.Context, kind cmdKind, device *device, extraEnv []string, bin string, extraArgs []string) (context.Context, context.CancelFunc, []string, []string) {
	// 超时分级
	var cmdCtx context.Context
	var cancel context.CancelFunc
	switch kind {
	case cmdKindShort:
		cmdCtx, cancel = context.WithTimeout(ctx, shortCmdTimeout)
	case cmdKindMedium:
		cmdCtx, cancel = context.WithTimeout(ctx, mediumCmdTimeout)
	default:
		// 长命令：直接使用父 context（可取消，无固定超时）
		cmdCtx = ctx
	}

	// 判断是否是列表命令（idevice_id -l，不需要 -u）
	needUDID := device != nil && !isListCommand(bin, extraArgs)

	// 是否是网络设备（与远端 USB 隧道互斥）
	isNetwork := device != nil && !device.remoteConnection && device.Connection == connectionTypeDesc(connectTypeNetwork)

	// 构造参数
	var args []string
	if isNetwork {
		args = append(args, "-n")
	}
	if needUDID {
		args = append(args, "-u", device.UDID)
	}
	args = append(args, extraArgs...)

	// 构造环境变量（一律 cmd.Env，禁用 os.Setenv 全局注入）；
	// 统一剥离父进程继承的 socket/OpenSSL 覆盖与备份诊断开关，确保三通道互斥隔离。
	env := baseSubprocessEnv()
	switch {
	case device != nil && device.remoteConnection:
		env = append(env, app.remoteIdeviceEnvVars()...)
	case isNetwork:
		env = append(env, netmuxdEnvVars()...)
	default:
		env = append(env, app.usbIdeviceEnvVars()...)
	}
	env = append(env, extraEnv...) // 密码等敏感值仅经 env

	return cmdCtx, cancel, args, env
}

func (app *application) runIdeviceCmdStreamEnv(ctx context.Context, kind cmdKind, device *device, extraEnv []string, bin string, stdout, stderr io.Writer, extraArgs ...string) error {
	if err := app.usbMuxBlockError(device); err != nil {
		return err
	}
	release, err := app.beginConnectionCommand()
	if err != nil {
		return err
	}
	defer release()
	linked, cancelRoot := context.WithCancel(ctx)
	stopRoot := context.AfterFunc(app.rootCtx, cancelRoot)
	defer cancelRoot()
	defer stopRoot()
	ctx = linked
	cmdCtx, cancel, args, env := app.ideviceCommand(ctx, kind, device, extraEnv, bin, extraArgs)
	if cancel != nil {
		defer cancel()
	}
	var runErr error
	if app.streamCmdRunner != nil {
		runErr = app.streamCmdRunner.Run(cmdCtx, bin, args, env, stdout, stderr)
	} else if app.cmdRunner != nil {
		// 兼容现有注入式单元测试；生产路径不设置 cmdRunner，因此始终真正流式执行。
		var out []byte
		out, runErr = app.cmdRunner(cmdCtx, bin, args, env)
		if len(out) > 0 {
			_, _ = stdout.Write(out)
		}
	} else {
		runErr = (defaultStreamCmdRunner{}).Run(cmdCtx, bin, args, env, stdout, stderr)
	}
	// 子进程因 context 取消/超时被信号终止时 exec.Cmd.Run 可能只返回 *exec.ExitError；
	// 在保留原错误的同时并入 cmdCtx.Err()，确保上游可识别取消/超时原因。
	if runErr != nil && cmdCtx.Err() != nil && !errors.Is(runErr, cmdCtx.Err()) {
		return fmt.Errorf("%w: %w", cmdCtx.Err(), runErr)
	}
	return runErr
}

// isListCommand 判断是否是 idevice_id -l 列表命令（不需要 -u UDID）。
func isListCommand(bin string, args []string) bool {
	if !strings.HasSuffix(bin, "idevice_id") {
		return false
	}
	for _, a := range args {
		if a == "-l" {
			return true
		}
	}
	return false
}

// ---- nextWatchdogDelay：指数退避计算 ----

// nextWatchdogDelay 返回下一次退避延迟（翻倍但不超过 watchdogMaxDelay）。
func nextWatchdogDelay(current time.Duration) time.Duration {
	next := current * 2
	if next > watchdogMaxDelay {
		return watchdogMaxDelay
	}
	return next
}

// ---- listDevicesFromBothSockets：双 socket 查询 ----

// listDevicesFromBothSockets 分别从 usbmuxd 和 netmuxd 获取设备列表。
//
//   - USB 列表：默认 socket 的 idevice_id -l（本地 USB）
//   - 网络列表：netmuxd env 的 idevice_id -l -n
func (app *application) listDevicesFromBothSockets() (usbDevices, netDevices map[string]*device) {
	app.scanConnections(app.rootCtx)
	app.mu.RLock()
	defer app.mu.RUnlock()
	usbDevices, netDevices, _ = app.connectionListsUnsafe()
	return
}

// parseDeviceList 解析 idevice_id 输出，格式："UDID (ConnectionType)\n"
func parseDeviceList(output string) map[string]*device {
	result := make(map[string]*device)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		udid := parts[0]
		// idevice_id -l（USB 默认 socket，不加 -n）输出裸 UDID、无后缀 → 默认按 USB；
		// idevice_id -l -n（netmuxd）输出 "UDID (Network)" → 取括号内类型。
		connType := connectTypeUSB
		if len(parts) >= 2 {
			connType = strings.ToLower(strings.Trim(strings.Join(parts[1:], " "), "()"))
		}
		result[udid] = &device{
			UDID:       udid,
			Connection: connectionTypeDesc(connType),
			IsOnline:   true,
		}
	}
	return result
}

// mergeDeviceLists 合并 USB 和网络设备列表，同 UDID 时 USB 优先。
func mergeDeviceLists(usbDevices, netDevices map[string]*device) map[string]*device {
	merged := make(map[string]*device)

	// 先放入网络设备
	for udid, dev := range netDevices {
		merged[udid] = dev
	}
	// USB 设备覆盖（USB 优先）
	for udid, dev := range usbDevices {
		merged[udid] = dev
	}

	return merged
}

// netmuxd 同步动作（纯字符串常量，便于测试）。
const (
	netmuxdNoop   = ""
	netmuxdReplay = "replay"
	netmuxdReset  = "reset"
)

// netmuxdSyncDecision 根据设备 IP 的新旧值决定 netmuxd 同步动作：
//   - 旧 IP 非空且发生变更（改址或清空）→ reset：netmuxd 不会更新已存 UDID 的地址，
//     必须重启清掉旧条目，再重放当前所有 IP，否则旧 IP 残留。
//   - 新增 IP（旧空新非空）或不变但仍有 IP → replay：add_device 幂等。
//   - 否则 → noop。
func netmuxdSyncDecision(oldIP, newIP string) string {
	if oldIP != "" && newIP != oldIP {
		return netmuxdReset
	}
	if newIP != "" {
		return netmuxdReplay
	}
	return netmuxdNoop
}

// ---- replayAddDevice：add_device 重放 ----

// replayAddDevice 对所有「有 NetworkAddress 但当前不在 netmuxd Network 列表」的设备调用 add_device。
// 时机：① netmuxd 启动后 ② 保存含 IP 配置后 ③ netmuxd 看门狗重启后。
// 先查再加，不盲目重放（避免 helper panic 刷屏）。
func (app *application) replayAddDevice() {
	release, err := app.beginConnectionTask(nil)
	if err != nil {
		return
	}
	defer release()
	result := app.scanConnection(app.rootCtx, connectionWiFi, false)
	if result.err != nil {
		return
	}
	currentNetDevices := result.devices

	// 2. 读取所有配置（持短读锁）
	app.mu.RLock()
	cfgs := make(map[string]*backupConfig, len(app.configs))
	for udid, cfg := range app.configs {
		cfgs[udid] = cloneBackupConfig(cfg)
	}
	app.mu.RUnlock()

	// 3. 对「有 IP 且不在当前列表」的设备调用 add_device
	for udid, cfg := range cfgs {
		if cfg == nil || cfg.NetworkAddress == "" || cfg.RemovedAt != nil {
			continue
		}
		if _, alreadyIn := currentNetDevices[udid]; alreadyIn {
			app.addDebugLog(udid, fmt.Sprintf("event=network.already_registered Skipping add_device ip=%s", cfg.NetworkAddress))
			continue
		}
		app.addInfoLog(udid, fmt.Sprintf("event=network.registering udid=%s ip=%s", udid, cfg.NetworkAddress))
		app.callAddDevice(udid, cfg.NetworkAddress)
	}
}

// currentNetmuxdDevices 通过 idevice_id -l -n（netmuxd env）获取当前 netmuxd 设备列表。
func (app *application) currentNetmuxdDevices() (map[string]*device, error) {
	return app.currentNetmuxdDevicesContext(app.rootCtx)
}

func (app *application) currentNetmuxdDevicesContext(parent context.Context) (map[string]*device, error) {
	result := app.scanConnection(parent, connectionWiFi, false)
	return result.devices, result.err
}

// wifiLockdownPort 设备在 Wi-Fi 上 lockdownd 的监听端口；端口可达不代表已注册到 netmuxd。
const wifiLockdownPort = "62078"

// reachableTCP 探测 addr 能否建立 TCP 连接，返回 (是否可达, 英文诊断)。
func reachableTCP(addr string, timeout time.Duration) (bool, string) {
	return reachableTCPContext(context.Background(), addr, timeout)
}

func reachableTCPContext(ctx context.Context, addr string, timeout time.Duration) (bool, string) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err == nil {
		_ = conn.Close()
		return true, ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no route to host"):
		return false, "No route to host; the device may be on a different Wi-Fi network/subnet or its IP address may have changed"
	case strings.Contains(msg, "timeout"):
		return false, "Connection timed out; the device may be offline, asleep, or isolated by the network"
	case strings.Contains(msg, "refused"):
		return false, "Connection refused; no service is listening on this port (Wi-Fi sync may be disabled)"
	default:
		return false, "Connection failed: " + err.Error()
	}
}

// wifiReachable 探测设备 IP 的 lockdown-over-Wi-Fi 端口（62078）是否可达。
func wifiReachable(ip string) (bool, string) {
	return reachableTCP(net.JoinHostPort(ip, wifiLockdownPort), 4*time.Second)
}

// probeReachable 经可注入探针判断 IP 可达性（测试可注入 stub，避免真实拨号）。
func (app *application) probeReachable(ip string) (bool, string) {
	if app.reachProbe != nil {
		return app.reachProbe(ip)
	}
	return wifiReachable(ip)
}

// callAddDevice 调用 add_device 二进制并处理 Failure/Success 语义。
// add_device 语义（已真机验证）：
//   - 首次注入 → "Success"
//   - 已存在设备再次调用 → helper 可能 panic 或一直等待响应，应先查注册表避免重复
//   - 死 IP → "Failure"
func (app *application) callAddDevice(udid, ip string) error {
	ctx := app.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return app.callAddDeviceContext(ctx, udid, ip)
}

func (app *application) callAddDeviceContext(parent context.Context, udid, ip string) error {
	release, taskErr := app.beginConnectionTask(nil)
	if taskErr != nil {
		return taskErr
	}
	defer release()
	if err := parent.Err(); err != nil {
		return err
	}
	app.mu.Lock()
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.Unlock()
		return err
	}
	if app.deviceRemovalBusyUnsafe(udid) {
		app.mu.Unlock()
		// 已注册时只是查询，不干扰正在进行的备份；未注册时禁止重连。
		devices, err := app.currentNetmuxdDevicesContext(parent)
		if err != nil {
			return errConnectionUnavailable
		}
		if _, exists := devices[udid]; exists {
			return nil
		}
		return errDeviceBusy
	}
	if app.networkRegistrations == nil {
		app.networkRegistrations = make(map[string]bool)
	}
	app.networkRegistrations[udid] = true
	app.mu.Unlock()
	defer func() { app.mu.Lock(); delete(app.networkRegistrations, udid); app.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(parent, shortCmdTimeout)
	defer cancel()
	// 先快速探测可达性：避免 add_device 连不可达 IP 时耗尽超时。
	probe := app.reachProbe
	if probe == nil {
		probe = func(ip string) (bool, string) {
			return reachableTCPContext(ctx, net.JoinHostPort(ip, wifiLockdownPort), 4*time.Second)
		}
	}
	if ok, reason := probe(ip); !ok {
		app.addWarnLog(udid, fmt.Sprintf("event=network.ip_unreachable Skipping add_device ip=%s detail=%s", ip, reason))
		return operationError(i18n.IPConnectionFailed, nil, reason)
	}
	// 已注册设备重复添加可能触发 helper panic。
	result := app.scanConnection(ctx, connectionWiFi, false)
	if result.err != nil {
		return errConnectionUnavailable
	}
	if _, exists := result.devices[udid]; exists {
		return nil
	}

	runner := app.cmdRunner
	if runner == nil {
		runner = defaultCmdRunner
	}

	// helper 默认连接 USB unix socket，必须显式指向接收 AddDevice 的 netmuxd，并剔除继承覆盖与诊断变量。
	env := baseSubprocessEnv()
	env = withEnvOverride(env, "USBMUXD_SOCKET_ADDRESS", netmuxdAddr)
	env = withEnvOverride(env, "OPENSSL_CONF", opensslConfPath)
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := runner(ctx, cmdAddDevice, []string{udid, ip}, env)
	output := strings.TrimSpace(string(out))
	if parent.Err() != nil {
		return parent.Err()
	}
	// helper 可能在注册已成功时仍等待响应；以注册表复核超时/未知响应。
	if err != nil || !strings.Contains(output, "Success") {
		verifyCtx, verifyCancel := context.WithTimeout(parent, 2*time.Second)
		devices, queryErr := app.currentNetmuxdDevicesContext(verifyCtx)
		_, registered := devices[udid]
		verifyCancel()
		if queryErr == nil && registered {
			app.addInfoLog(udid, fmt.Sprintf("event=network.registration_confirmed Device registry confirms registration ip=%s", ip))
			app.requestConnectionRefresh()
			return nil
		}
	}

	if err != nil {
		app.addWarnLog(udid, fmt.Sprintf("event=network.registration_failed ip=%s error=%v output=%q", ip, err, output))
		return i18n.NewError(i18n.IPDeviceOffline, nil)
	}

	switch {
	case strings.Contains(output, "Success"):
		app.addInfoLog(udid, fmt.Sprintf("event=network.registered ip=%s", ip))
		app.requestConnectionRefresh()
		return nil
	case strings.Contains(output, "Failure"):
		app.addWarnLog(udid, fmt.Sprintf("event=network.registration_rejected Device remains unregistered ip=%s", ip))
		return i18n.NewError(i18n.IPDeviceOffline, nil)
	default:
		app.addWarnLog(udid, fmt.Sprintf("event=network.registration_unconfirmed ip=%s output=%q", ip, output))
		return i18n.NewError(i18n.IPDeviceOffline, nil)
	}
}

// ---- 统一进程监督（supervisor）----

// backoffStart 返回看门狗退避基数（测试可通过 watchdogBaseDelay 调小）。
func (app *application) backoffStart() time.Duration {
	if app.watchdogBaseDelay > 0 {
		return app.watchdogBaseDelay
	}
	return watchdogInitDelay
}

// launchMux 创建一个受监督的子进程（生产用真实 exec，测试用注入的 fake）。
func (app *application) launchMux(ctx context.Context, name string, args ...string) muxProcess {
	var proc muxProcess
	if app.muxProcFactory != nil {
		proc = app.muxProcFactory(ctx, name, args...)
	} else {
		cmd := newExecCmd(ctx, name, args...)
		cmd.SetStdout(os.Stdout)
		cmd.SetStderr(os.Stderr)
		grace := 3 * time.Second
		if name == cmdUSBMuxd {
			// 官方 usbmuxd 清理 USB 传输可能略超 3s，放宽优雅退出宽限到 5s。
			grace = 5 * time.Second
		}
		cmd.SetGracefulCancel(grace)
		proc = cmd
	}

	if configurable, ok := proc.(muxProcessEnv); ok {
		// 统一剥离父进程继承的 socket/OpenSSL 覆盖与备份诊断变量。
		env := baseSubprocessEnv()
		switch name {
		case cmdNetmuxd:
			configurable.SetEnv(withEnvOverride(env, "RUST_LOG", "netmuxd="+app.runtimeConfig.NetmuxdLogLevel))
		case cmdUSBMuxd:
			configurable.SetEnv(withoutEnv(env, "RUST_LOG"))
		}
	}
	return proc
}

func withEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	overridden := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			overridden = append(overridden, item)
		}
	}
	return append(overridden, prefix+value)
}

// healthyRunThreshold 进程运行超过此时长视为「健康」，崩溃后重启用基础退避，不累积。
const healthyRunThreshold = 30 * time.Second

// sleepOrDone 等待 d，或在 ctx 取消时提前返回。返回 true 表示睡满，false 表示被取消。
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// superviseMux 在单个 goroutine 中监督 name+args 进程：意外退出则指数退避重启，
// 直到 ctx 被取消才返回。onRestart（非 nil）在每次「重启」（非首次启动）成功后异步触发。
//
// 关键：整个生命周期只有这一个 goroutine、一个 ctx。重启是循环内原地重新拉起，
// 不再调用会另起看门狗的函数 —— 杜绝旧实现「重启后泄漏 + 停不掉 + 抢 Wait」的 bug。
func (app *application) superviseMux(ctx context.Context, label, name string, args []string, onRestart func()) {
	delay := app.backoffStart()
	first := true
	firstAttempt := true
	lastRunHealthy := true

	for {
		if ctx.Err() != nil {
			return
		}
		if !firstAttempt && name == cmdUSBMuxd && app.shouldGuardUSBMuxSocket() {
			socketPath, probe, mountinfo := app.probeUSBMuxSocket(ctx)
			if ctx.Err() != nil {
				return
			}
			if probe.OwnProcessStopping {
				app.addWarnLog("SYSTEM", fmt.Sprintf("event=usb.previous_instance_stopping detail=%q retry_after=%v", sanitizeSocketGuardDetail(probe.Detail), delay))
				if !sleepOrDone(ctx, delay) {
					return
				}
				delay = nextWatchdogDelay(delay)
				continue
			}
			if probe.Conflict != usbSocketConflictNone {
				app.markUSBMuxConflict(socketPath, probe)
				return
			}
			if app.usbSocketGuard == nil {
				if failProbe, prepErr := app.prepareUSBMuxDWithProbe(ctx, socketPath, probe, mountinfo); prepErr != nil {
					app.markUSBMuxConflict(socketPath, failProbe)
					return
				}
			}
		}
		firstAttempt = false
		proc := app.launchMux(ctx, name, args...)
		if err := proc.Start(); err != nil {
			app.addErrorLog("SYSTEM", fmt.Sprintf("event=service.start_failed service=%s error=%v", label, err))
			if name == cmdUSBMuxd {
				lastRunHealthy = false
				app.recordConnectionProcessFailure(connectionUSB, "service_not_running")
			}
			if !sleepOrDone(ctx, delay) {
				return
			}
			delay = nextWatchdogDelay(delay)
			continue
		}

		if name == cmdUSBMuxd {
			childPID := 0
			if withPID, ok := proc.(interface{ PID() int }); ok {
				childPID = withPID.PID()
			}
			if !first && !lastRunHealthy {
				app.connectionUSBProcessStartedAfterCrash(childPID)
			} else {
				app.connectionUSBProcessStarted(childPID)
			}
		}
		if name == cmdNetmuxd {
			app.connectionProcessStarted(connectionWiFi)
		}
		if first {
			app.addInfoLog("SYSTEM", label+" event=service.started")
			first = false
		} else {
			app.addInfoLog("SYSTEM", label+" event=service.restarted")
			if onRestart != nil {
				go onRestart()
			}
		}

		startedAt := time.Now()
		waitErr := proc.Wait()
		if name == cmdUSBMuxd {
			app.connectionProcessExited(connectionUSB)
		}
		exitKind := classifyMuxExit(waitErr, proc)

		// 区分主动停止与意外退出
		select {
		case <-ctx.Done():
			if exitKind == "forced_kill" {
				app.addWarnLog("SYSTEM", fmt.Sprintf("%s event=service.stopped exit=%s error=%v", label, exitKind, waitErr))
			} else {
				app.addInfoLog("SYSTEM", fmt.Sprintf("%s event=service.stopped exit=%s", label, exitKind))
			}
			return
		default:
		}

		// 健康运行过 → 重置退避，避免一次偶发崩溃后用上一次累积的长延迟
		lastRunHealthy = time.Since(startedAt) >= healthyRunThreshold
		if lastRunHealthy {
			delay = app.backoffStart()
		}
		if name == cmdUSBMuxd {
			app.recordConnectionProcessFailure(connectionUSB, "service_not_running")
		}

		if waitErr != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=service.exited service=%s error=%v exit=%s restart_after=%v", label, waitErr, exitKind, delay))
		} else {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=service.exited service=%s exit=%s restart_after=%v", label, exitKind, delay))
		}
		// 进程刚退出即立刻检查是否被外部接管，避免退避等待窗口内 USB 枚举继续访问外部 socket。
		if name == cmdUSBMuxd && app.shouldGuardUSBMuxSocket() {
			socketPath, probe, _ := app.probeUSBMuxSocket(ctx)
			if ctx.Err() != nil {
				return
			}
			if probe.Conflict != usbSocketConflictNone {
				app.markUSBMuxConflict(socketPath, probe)
				return
			}
		}
		if !sleepOrDone(ctx, delay) {
			return
		}
		delay = nextWatchdogDelay(delay)
	}
}

// ---- netmuxd 进程生命周期（基于 superviseMux）----

// StartNetmuxd 启动 netmuxd 守护进程（单 goroutine 监督，重启后重放 add_device）。
func (app *application) StartNetmuxd() error {
	app.netMuxLifecycleMu.Lock()
	defer app.netMuxLifecycleMu.Unlock()
	return app.startNetmuxdLocked()
}

func (app *application) startNetmuxdLocked() error {
	if err := app.rootCtx.Err(); err != nil {
		return err
	}
	if app.netMuxState == muxRunning || app.netMuxState == muxStarting {
		return nil
	}
	if app.netMuxState == muxStopping {
		return fmt.Errorf("netmuxd is stopping")
	}
	app.netMuxState = muxStarting
	ctx, cancel := context.WithCancel(app.rootCtx)
	done := make(chan struct{})
	app.netMuxGeneration++
	generation := app.netMuxGeneration
	app.netmuxdCancel = cancel
	app.netmuxdDone = done
	app.netMuxState = muxRunning

	go func() {
		defer func() {
			close(done)
			app.netMuxLifecycleMu.Lock()
			if app.netMuxGeneration == generation && app.netmuxdDone == done {
				app.netmuxdCancel = nil
				app.netmuxdDone = nil
				app.netMuxState = muxStopped
			}
			app.netMuxLifecycleMu.Unlock()
		}()
		app.superviseMux(ctx, "netmuxd", cmdNetmuxd,
			[]string{"--disable-unix", "--disable-usb", "--host", "127.0.0.1"}, app.replayAddDevice)
	}()

	// 生产环境等待端口就绪（不持锁）；测试注入工厂时跳过
	if app.muxProcFactory == nil {
		if !waitForDialReadyContext(ctx, "tcp", netmuxdAddr, 10*time.Second) {
			app.addWarnLog("SYSTEM", "event=network.netmuxd_not_ready Port was not ready within 10s; watchdog will retry")
		}
	}
	return nil
}

// StopNetmuxd 停止 netmuxd 守护进程（cancel + 等 supervisor 退出，全程不持锁阻塞）。
func (app *application) StopNetmuxd() {
	app.netMuxLifecycleMu.Lock()
	defer app.netMuxLifecycleMu.Unlock()
	app.stopNetmuxdLocked()
}

func (app *application) stopNetmuxdLocked() {
	if app.netMuxState == muxStopped {
		return
	}
	app.netMuxState = muxStopping
	cancel := app.netmuxdCancel
	done := app.netmuxdDone
	generation := app.netMuxGeneration

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			app.addWarnLog("SYSTEM", "event=network.netmuxd_stop_timeout Timed out waiting for exit")
			return
		}
	}
	if app.netMuxGeneration == generation {
		app.netmuxdCancel = nil
		app.netmuxdDone = nil
		app.netMuxState = muxStopped
	}
}

// RestartNetmuxd 重启 netmuxd 守护进程并重放 add_device（无固定 sleep）。
func (app *application) restartNetmuxdProcess() error {
	app.netMuxLifecycleMu.Lock()
	defer app.netMuxLifecycleMu.Unlock()
	app.addInfoLog("SYSTEM", "event=network.netmuxd_restarting")
	app.stopNetmuxdLocked()
	if err := app.startNetmuxdLocked(); err != nil {
		app.addErrorLog("SYSTEM", fmt.Sprintf("event=network.netmuxd_restart_failed error=%v", err))
		return err
	}
	app.addInfoLog("SYSTEM", "event=network.netmuxd_restarted")
	return nil
}

// ---- 就绪探测：轮询等待 socket 可连 ----

// waitForSocketReady 轮询等待 TCP 端口可连（最多等 timeout）。
func waitForSocketReady(addr string, timeout time.Duration) bool {
	return waitForDialReady("tcp", addr, timeout)
}

// waitForUnixSocketReady 轮询等待 unix socket 可连（最多等 timeout）。
func waitForUnixSocketReady(path string, timeout time.Duration) bool {
	return waitForDialReady("unix", path, timeout)
}

func waitForDialReady(network, addr string, timeout time.Duration) bool {
	return waitForDialReadyContext(context.Background(), network, addr, timeout)
}

func waitForDialReadyContext(parent context.Context, network, addr string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	for ctx.Err() == nil {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			conn.Close()
			return true
		}
		if !sleepOrDone(ctx, 200*time.Millisecond) {
			return false
		}
	}
	return false
}

// usbmuxdArgs 返回官方 libimobiledevice/usbmuxd 的启动参数。
// 锁定上游 78a75a31 默认前台运行并输出到 stderr（不传 -f/-b/-U）；传入 -p（--no-preflight）
// 交由 Go 统一完成热插拔单飞配对闭环，传入 -P 使用当前 EUID 隔离的非 sticky 私有 pidfile 目录
// （/var/run/iosbk-usb-<euid>/usbmuxd.pid）；Tier 1 本地 USB 容器需 device_cgroup_rules: ["c 189:* rw"]
// 并保留 /run/udev:ro；仅在显式 DEBUG 诊断模式下附加 -v。
func (app *application) usbmuxdArgs() []string {
	args := []string{"-p", "-P", app.usbMuxPrivatePIDFile(app.usbMuxSocketPath())}
	if app.runtimeConfig.USBMuxdVerbose {
		args = append(args, "-v")
	}
	return args
}

// StartUSBMuxD 启动 usbmuxd 守护进程（单 goroutine 监督，意外退出自动重启）。
// 不再用 pkill / 固定 time.Sleep / 持锁 sleep —— 清理只删陈旧锁文件，就绪靠 socket 探测。
func (app *application) StartUSBMuxD() error {
	app.usbMuxLifecycleMu.Lock()
	defer app.usbMuxLifecycleMu.Unlock()
	return app.startUSBMuxDLocked()
}

func (app *application) startUSBMuxDLocked() error {
	if err := app.rootCtx.Err(); err != nil {
		return err
	}
	switch app.effectiveUSBMode() {
	case usbModeDisabled:
		app.addInfoLog("SYSTEM", "event=usb.disabled mode=disabled action=skip_bundled_usbmuxd")
		return nil
	case usbModeExternal:
		app.addInfoLog("SYSTEM", fmt.Sprintf("event=usb.external_mode socket=%s action=skip_bundled_usbmuxd", app.runtimeConfig.ExternalUSBMuxdSocket))
		return nil
	}
	if app.usbMuxState == muxRunning || app.usbMuxState == muxStarting {
		return nil
	}
	if app.usbMuxState == muxStopping {
		app.addWarnLog("SYSTEM", "event=usb.previous_instance_stopping detail=\"previous bundled usbmuxd supervisor still stopping\"")
		return errUSBMuxdStopping
	}
	app.usbMuxState = muxStarting

	// 先检查 /var/run/usbmuxd 与 /var/run/usbmuxd.pid 归属，再清理确认可删的陈旧 socket；
	// 若被外部挂载或宿主机进程占用，直接降级本地 USB，绝不盲删外部 socket 或 pidfile；
	// 若仅是停止超时残留的自家旧子进程持锁，返回可重试状态而非误判 manual_required。
	if app.shouldGuardUSBMuxSocket() {
		socketPath, probe, mountinfo := app.probeUSBMuxSocket(app.rootCtx)
		if probe.OwnProcessStopping {
			app.usbMuxState = muxStopped
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=usb.previous_instance_stopping detail=%q", sanitizeSocketGuardDetail(probe.Detail)))
			return errUSBMuxdStopping
		}
		if probe.Conflict != usbSocketConflictNone {
			app.usbMuxState = muxStopped
			app.markUSBMuxConflict(socketPath, probe)
			return errUSBMuxSocketOccupied
		}
		if app.usbSocketGuard == nil {
			if failProbe, prepErr := app.prepareUSBMuxDWithProbe(app.rootCtx, socketPath, probe, mountinfo); prepErr != nil {
				app.usbMuxState = muxStopped
				app.markUSBMuxConflict(socketPath, failProbe)
				return prepErr
			}
		}
		app.clearUSBMuxConflict()
	}

	app.mu.Lock()
	app.usbMuxManaged = true
	app.usbMuxProcessUp = false
	app.mu.Unlock()

	ctx, cancel := context.WithCancel(app.rootCtx)
	done := make(chan struct{})
	app.usbMuxGeneration++
	generation := app.usbMuxGeneration
	app.usbmuxdCancel = cancel
	app.usbmuxdDone = done
	app.usbMuxState = muxRunning

	go func() {
		defer func() {
			close(done)
			app.usbMuxLifecycleMu.Lock()
			if app.usbMuxGeneration == generation && app.usbmuxdDone == done {
				app.usbmuxdCancel = nil
				app.usbmuxdDone = nil
				app.usbMuxState = muxStopped
			}
			app.usbMuxLifecycleMu.Unlock()
		}()
		app.superviseMux(ctx, "usbmuxd", cmdUSBMuxd, app.usbmuxdArgs(), nil)
	}()

	// 生产环境等待 unix socket 就绪（不持锁）；测试注入工厂时跳过
	if app.muxProcFactory == nil {
		if !waitForDialReadyContext(ctx, "unix", app.usbMuxSocketPath(), 10*time.Second) {
			app.addWarnLog("SYSTEM", "event=usb.socket_not_ready Socket was not ready within 10s; watchdog will retry")
		}
	}
	return nil
}

// StopUSBMuxD 停止 usbmuxd 守护进程（cancel + 等 supervisor 退出，全程不持锁阻塞）。
func (app *application) StopUSBMuxD() {
	app.usbMuxLifecycleMu.Lock()
	defer app.usbMuxLifecycleMu.Unlock()
	app.stopUSBMuxDLocked()
}

func (app *application) stopUSBMuxDLocked() {
	if app.usbMuxState == muxStopped {
		return
	}
	app.usbMuxState = muxStopping
	cancel := app.usbmuxdCancel
	done := app.usbmuxdDone
	generation := app.usbMuxGeneration

	if cancel != nil {
		app.addInfoLog("SYSTEM", "event=usb.stopping")
		cancel() // SetGracefulCancel：先 SIGINT，WaitDelay 后强制 kill
	}
	stopTimeout := app.usbStopTimeout
	if stopTimeout <= 0 {
		stopTimeout = 8 * time.Second // 略大于优雅退出 grace(5s)
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(stopTimeout):
			app.addWarnLog("SYSTEM", "event=usb.stop_timeout Timed out waiting for exit")
			return
		}
	}
	if app.usbMuxGeneration == generation {
		app.usbmuxdCancel = nil
		app.usbmuxdDone = nil
		app.usbMuxState = muxStopped
	}
	app.addInfoLog("SYSTEM", "event=usb.stopped")
}

// RestartUSBMuxD 重启 usbmuxd 守护进程（无固定 sleep；停止与就绪均为事件驱动）。
func (app *application) restartUSBMuxDProcess() error {
	app.usbMuxLifecycleMu.Lock()
	defer app.usbMuxLifecycleMu.Unlock()
	app.addInfoLog("SYSTEM", "event=usb.restarting")
	app.stopUSBMuxDLocked()
	if err := app.startUSBMuxDLocked(); err != nil {
		return fmt.Errorf("restart usbmuxd: %w", err)
	}
	app.addInfoLog("SYSTEM", "event=usb.restarted")
	return nil
}
