package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	connectionUSB          = 0
	connectionWiFi         = 1
	connectionListTimeout  = 3 * time.Second
	connectionStartupGrace = 15 * time.Second
)

var errConnectionRestarting = errors.New("connection service is recovering; retry later")
var errConnectionUnavailable = errors.New("connection service is unavailable; device presence cannot be confirmed")

type connectionScan struct {
	devices              map[string]*device
	networkDevices       map[string]*device
	err                  error
	code                 string
	sequence, generation uint64
	completed            time.Time
}

type connectionFlight struct {
	done   chan struct{}
	result connectionScan
}

type connectionService struct {
	scan                                               connectionScan
	generation, sequence                               uint64
	failures                                           int
	health, phase, code                                string
	lastSuccess, healthySince, graceUntil, nextAttempt time.Time
	attempts                                           []time.Time
	backoff                                            int
	configRestart                                      bool
	notified                                           bool
}

type connectionServiceDTO struct {
	Connection  string `json:"connection"`
	Backend     string `json:"backend"`
	Health      string `json:"health"`
	Recovery    string `json:"recovery"`
	ErrorCode   string `json:"error_code,omitempty"`
	LastSuccess string `json:"last_success,omitempty"`
	NextAttempt string `json:"next_attempt,omitempty"`
	Attempts    int    `json:"attempts"`
	Reason      string `json:"reason,omitempty"`
}

// 状态、准入和代次均由 app.mu 保护；外部命令不持该锁。
func (app *application) connectionServicesUnsafe() []connectionServiceDTO {
	out := make([]connectionServiceDTO, 0, 2)
	usbMode := app.effectiveUSBMode()
	for logical, name := range []string{"usb", "wifi"} {
		if logical == connectionUSB && usbMode == usbModeDisabled {
			out = append(out, connectionServiceDTO{
				Connection: "usb",
				Backend:    "disabled",
				Health:     "disabled",
				Recovery:   "idle",
			})
			continue
		}
		s := app.connectionServices[logical]
		dto := connectionServiceDTO{Connection: name, Backend: "usbmuxd", Health: s.health, Recovery: s.phase, ErrorCode: s.code, Attempts: len(s.attempts)}
		if logical == connectionUSB && usbMode == usbModeExternal {
			dto.Backend = "external"
		}
		if logical == connectionWiFi {
			dto.Backend = "netmuxd"
		}
		if dto.Health == "" {
			dto.Health = "unknown"
		}
		if dto.Recovery == "" {
			dto.Recovery = "idle"
		}
		if !s.lastSuccess.IsZero() {
			dto.LastSuccess = app.inDeploymentTime(s.lastSuccess).Format(time.RFC3339)
		}
		if !s.nextAttempt.IsZero() {
			dto.NextAttempt = app.inDeploymentTime(s.nextAttempt).Format(time.RFC3339)
		}
		if dto.Recovery == "waiting_busy" {
			dto.Reason = "device_tasks"
		}
		out = append(out, dto)
	}
	return out
}

func parseConnectionLists(output []byte) (map[string]*device, map[string]*device, error) {
	return parseConnectionListsRemote(output, false)
}

func parseConnectionListsRemote(output []byte, remote bool) (map[string]*device, map[string]*device, error) {
	usb, network := make(map[string]*device), make(map[string]*device)
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 2 || !udidPattern.MatchString(fields[0]) {
			return nil, nil, fmt.Errorf("invalid device list format")
		}
		conn := connectTypeUSB
		if len(fields) == 2 {
			switch strings.ToLower(fields[1]) {
			case "(usb)":
			case "(network)":
				conn = connectTypeNetwork
			default:
				return nil, nil, fmt.Errorf("invalid connection type")
			}
		}
		d := &device{UDID: fields[0], Connection: connectionTypeDesc(conn), IsOnline: true, remoteConnection: remote}
		if conn == connectTypeUSB {
			usb[d.UDID] = d
		} else {
			network[d.UDID] = d
		}
	}
	return mergeDeviceLists(usb, network), network, nil
}

func connectionErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errUSBMuxSocketOccupied) {
		return connectionErrSocketOccupied
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "query_timeout"
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, exec.ErrNotFound) {
		return "tool_unavailable"
	}
	return "query_failed"
}

// 同一物理后端只允许一个枚举在途；并发请求共享观测，不重复计数。
func (app *application) scanConnection(parent context.Context, backend int, recovery bool) connectionScan {
	app.mu.Lock()
	if parent.Err() != nil {
		app.mu.Unlock()
		return connectionScan{err: parent.Err()}
	}
	if app.connectionRecoveryActive && !recovery {
		app.mu.Unlock()
		return connectionScan{err: errConnectionRestarting}
	}
	if backend == connectionUSB && app.effectiveUSBMode() == usbModeDisabled {
		s := &app.connectionServices[backend]
		result := connectionScan{
			sequence:   s.scan.sequence,
			generation: s.generation,
			completed:  app.nowTime(),
		}
		app.mu.Unlock()
		return result
	}
	// 外部占用 /var/run/usbmuxd 或本地 USB 守护进程尚未处于运行态（含崩溃退避期）时，
	// 不调用 idevice_id 探测默认 socket，避免隐式退化为未声明的外部模式。
	if backend == connectionUSB && app.usbMuxConflict {
		s := &app.connectionServices[backend]
		result := connectionScan{
			err:        errUSBMuxSocketOccupied,
			code:       connectionErrSocketOccupied,
			sequence:   s.scan.sequence,
			generation: s.generation,
			completed:  app.nowTime(),
		}
		app.mu.Unlock()
		return result
	}
	if backend == connectionUSB && app.usbMuxManaged && !app.usbMuxProcessUp {
		s := &app.connectionServices[backend]
		result := connectionScan{
			err:        errConnectionUnavailable,
			code:       "service_not_running",
			sequence:   s.scan.sequence,
			generation: s.generation,
			completed:  app.nowTime(),
		}
		app.mu.Unlock()
		if !recovery && parent.Err() == nil && app.rootCtx.Err() == nil {
			return app.recordConnectionProcessFailure(backend, "service_not_running")
		}
		return result
	}
	if flight := app.connectionFlights[backend]; flight != nil {
		app.mu.Unlock()
		select {
		case <-parent.Done():
			return connectionScan{err: parent.Err()}
		case <-flight.done:
			return flight.result
		}
	}
	flight := &connectionFlight{done: make(chan struct{})}
	app.connectionFlights[backend] = flight
	s := &app.connectionServices[backend]
	s.sequence++
	result := connectionScan{sequence: s.sequence, generation: s.generation}
	app.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, connectionListTimeout)
	stop := context.AfterFunc(app.rootCtx, cancel)
	defer stop()
	args := []string{"-l"}
	runner := app.cmdRunner
	if runner == nil {
		runner = defaultConnectionListRunner
	}
	// 移除外部继承的 socket/OpenSSL 覆盖与备份诊断开关，按通道互斥注入目标 socket。
	env := baseSubprocessEnv()
	if backend == connectionRemote {
		if !app.remoteDeviceConnected() {
			result.err = errConnectionUnavailable
			result.code = "query_failed"
			result.completed = app.nowTime()
			app.mu.Lock()
			flight.result = result
			app.connectionFlights[backend] = nil
			close(flight.done)
			app.mu.Unlock()
			return result
		}
		env = append(env, app.remoteIdeviceEnvVars()...)
	} else if backend == connectionWiFi {
		env = append(env, netmuxdEnvVars()...)
		args = append(args, "-n")
	} else {
		env = append(env, app.usbIdeviceEnvVars()...)
	}
	out, err := runner(ctx, cmdIdeviceID, args, env)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		result.devices, result.networkDevices, err = parseConnectionListsRemote(out, backend == connectionRemote)
		if err != nil {
			result.code = "invalid_response"
		}
	}
	cancel()
	result.err = err
	if result.code == "" {
		result.code = connectionErrorCode(err)
	}
	result.completed = app.nowTime()
	if parent.Err() == nil && app.rootCtx.Err() == nil && !errors.Is(err, context.Canceled) {
		app.publishConnectionScan(backend, result)
	}
	app.mu.Lock()
	if result.generation != app.connectionServices[backend].generation {
		result.err = errConnectionUnavailable
		result.devices = nil
		result.networkDevices = nil
	}
	flight.result = result
	app.connectionFlights[backend] = nil
	close(flight.done)
	app.mu.Unlock()
	return result
}

func withoutEnv(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, v := range env {
		if !strings.HasPrefix(v, key+"=") {
			out = append(out, v)
		}
	}
	return out
}

// baseSubprocessEnv 返回剥离父进程继承的 socket、OpenSSL 与备份诊断覆盖变量后的干净环境变量。
func baseSubprocessEnv() []string {
	env := withoutEnv(os.Environ(), "USBMUXD_SOCKET_ADDRESS")
	env = withoutEnv(env, "OPENSSL_CONF")
	env = withoutEnv(env, "IOSBK_BACKUP_DIAG")
	env = withoutEnv(env, "IOSBK_BACKUP_ACTIVITY")
	return env
}

func (app *application) publishConnectionScan(backend int, result connectionScan) {
	app.connectionPublishMu.Lock()
	defer app.connectionPublishMu.Unlock()
	app.mu.Lock()
	s := &app.connectionServices[backend]
	if result.generation != s.generation || result.sequence <= s.scan.sequence {
		app.mu.Unlock()
		return
	}
	previous := s.health
	s.scan = result
	if result.err == nil {
		if previous == "suspect" || previous == "unhealthy" {
			app.requestConnectionRefreshUnsafe()
		}
		s.health, s.code, s.failures = "healthy", "", 0
		if s.healthySince.IsZero() {
			s.healthySince = result.completed
		}
		if result.completed.Sub(s.healthySince) >= time.Minute {
			s.backoff = 0
			s.notified = false
		}
		s.lastSuccess = result.completed
		if s.phase != "restarting" && !s.configRestart {
			s.phase = "idle"
			s.nextAttempt = time.Time{}
		}
	} else {
		s.failures++
		s.healthySince = time.Time{}
		s.code, s.health = result.code, "suspect"
		if s.failures >= 3 {
			s.health = "unhealthy"
		}
		if isManualOnlyConnectionError(s.code) {
			s.phase = "manual_required"
		}
	}
	notifyFailure := backend != connectionRemote && result.err != nil &&
		!errors.Is(result.err, context.Canceled) && app.rootCtx.Err() == nil &&
		s.failures >= 3 && !result.completed.Before(s.graceUntil) && !s.notified
	if notifyFailure {
		s.notified = true
	}
	app.connectionRevision++
	revision := app.connectionRevision
	usb, network, valid := app.connectionListsUnsafe()
	newlyRemote := false
	if backend == connectionRemote && result.err == nil {
		for udid, d := range usb {
			if d != nil && d.remoteConnection && !app.isDeviceRemovedUnsafe(udid) && !app.deviceRemovalPending[udid] {
				cur := app.devices[udid]
				if cur == nil || !cur.remoteConnection || !cur.IsOnline {
					newlyRemote = true
					break
				}
			}
		}
	}
	app.mu.Unlock()
	if notifyFailure {
		name := "USB"
		if backend == connectionWiFi {
			name = "Wi-Fi"
		}
		app.notifySystemEvent("connection_service_unavailable", map[string]string{"backend": name})
	}
	newOnline, created := app.applyPresenceSnapshotValid(mergeDeviceLists(usb, network), network, result.completed, valid, revision)
	if created {
		_ = app.saveConfigs()
	}
	if backend == connectionRemote && result.err == nil {
		app.scheduleRemotePairing(newOnline || newlyRemote)
	}
	if result.err != nil && previous != "suspect" && previous != "unhealthy" {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connection.query_failed backend=%d generation=%d scan=%d code=%s", backend, result.generation, result.sequence, result.code))
	}
	app.broadcastStatus()
}

func (app *application) connectionListsUnsafe() (map[string]*device, map[string]*device, [3]bool) {
	lists := [2]map[string]*device{make(map[string]*device), make(map[string]*device)}
	valid := [3]bool{}
	for logical := 0; logical < 2; logical++ {
		if logical == connectionUSB && app.effectiveUSBMode() == usbModeDisabled {
			// disabled 模式下明确不存在本地 USB 设备，置 valid[0]=true 防止已配对离线设备永久卡死在 PresenceUnknown，
			// 同时下方逻辑仍保留远程连接器（iosbk-connector）桥接设备。
			valid[connectionUSB] = true
			continue
		}
		s := &app.connectionServices[logical]
		valid[logical] = s.scan.sequence != 0 && s.scan.generation == s.generation && s.scan.err == nil
		if !valid[logical] {
			continue
		}
		devices := s.scan.devices
		if logical == connectionWiFi {
			devices = s.scan.networkDevices
		}
		for udid, d := range devices {
			network := isNetworkConnection(d.Connection)
			if (logical == connectionWiFi) == network {
				lists[logical][udid] = cloneDevice(d)
			}
		}
	}
	if app.remoteBridgeEnabled() && app.remoteDeviceConnected() {
		s := &app.connectionServices[connectionRemote]
		valid[connectionRemote] = s.scan.sequence != 0 && s.scan.generation == s.generation && s.scan.err == nil
		if valid[connectionRemote] {
			for udid, d := range s.scan.devices {
				if !isNetworkConnection(d.Connection) {
					if _, exists := lists[0][udid]; !exists {
						lists[0][udid] = cloneDevice(d)
					}
				}
			}
		}
	} else {
		// 远程桥接未开启或已断开时，明确不存在远程连接设备，不依赖本地 USB 扫描状态。
		valid[connectionRemote] = true
	}
	return lists[0], lists[1], valid
}

func (app *application) scanConnections(ctx context.Context) {
	var wg sync.WaitGroup
	if app.remoteBridgeEnabled() && app.remoteDeviceConnected() {
		wg.Add(1)
		go func() { defer wg.Done(); app.scanConnection(ctx, connectionRemote, false) }()
	}
	for backend := 0; backend < 2; backend++ {
		if backend == connectionUSB && app.effectiveUSBMode() == usbModeDisabled {
			continue
		}
		wg.Add(1)
		go func(backend int) { defer wg.Done(); app.scanConnection(ctx, backend, false) }(backend)
	}
	wg.Wait()
}

// 列表查询只允许短暂收尾，不能沿用备份命令的 3 秒退出宽限。
func defaultConnectionListRunner(ctx context.Context, name string, args, env []string) ([]byte, error) {
	output := newTailBuffer(1 << 20)
	cmd := newExecCmd(ctx, name, args...)
	cmd.SetEnv(env)
	cmd.SetStdout(output)
	cmd.SetStderr(output)
	cmd.SetGracefulCancel(100 * time.Millisecond)
	err := cmd.Run()
	return output.Bytes(), err
}
