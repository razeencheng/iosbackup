package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// connectionAdmissionUnsafe 和重启占用在同一个 app.mu 边界内判定。
// 长流程必须在首个设备命令前进入，最后一个命令及收尾完成后释放。
func (app *application) connectionAdmissionUnsafe(d *device) error {
	if app.connectionClosed || app.rootCtx.Err() != nil {
		return context.Canceled
	}
	if app.connectionRecoveryActive {
		return errConnectionRestarting
	}
	for _, s := range app.connectionServices {
		if s.phase == "waiting_busy" {
			return errConnectionRestarting
		}
	}
	if d != nil {
		backend := connectionUSB
		if isNetworkConnection(d.Connection) {
			backend = connectionWiFi
		}
		if d.remoteConnection {
			backend = connectionRemote
		}
		if backend == connectionUSB && app.effectiveUSBMode() == usbModeDisabled {
			return errUSBDisabled
		}
		s := app.connectionServices[backend]
		if backend == connectionUSB && (app.usbMuxConflict || (app.usbMuxManaged && !app.usbMuxProcessUp)) {
			return errConnectionUnavailable
		}
		if d.PresenceUnknown || (s.scan.sequence != 0 && (s.scan.err != nil || s.scan.generation != s.generation)) {
			return errConnectionUnavailable
		}
	}
	return nil
}

func (app *application) beginConnectionTask(d *device) (func(), error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	if err := app.connectionAdmissionUnsafe(d); err != nil {
		return nil, err
	}
	return app.retainConnectionTaskUnsafe(), nil
}

func (app *application) retainConnectionTaskUnsafe() func() {
	app.connectionTasks++
	var once sync.Once
	return func() { once.Do(func() { app.mu.Lock(); app.connectionTasks--; app.mu.Unlock() }) }
}

// 底层命令也计数，但不拒绝等待中的恢复：已准入的多命令任务需要能完成收尾。
// 普通后台工作在流程入口使用 beginConnectionTask，避免持续接纳造成恢复饥饿。
func (app *application) beginConnectionCommand() (func(), error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.connectionClosed || app.rootCtx.Err() != nil {
		return nil, context.Canceled
	}
	if app.connectionRecoveryActive {
		return nil, errConnectionRestarting
	}
	return app.retainConnectionTaskUnsafe(), nil
}

func (app *application) connectionBusyUnsafe() bool {
	return app.connectionTasks > 0 || len(app.backupInProgress) > 0 || len(app.checkInProgress) > 0 || len(app.networkRegistrations) > 0 || len(app.activeDeviceCommands) > 0 || app.connectionFlights[0] != nil || app.connectionFlights[1] != nil || app.connectionFlights[connectionRemote] != nil
}

func (app *application) connectionTargets() []int {
	if app.effectiveUSBMode() != usbModeLocal {
		return []int{connectionWiFi}
	}
	return []int{connectionUSB, connectionWiFi}
}

func isManualOnlyConnectionError(code string) bool {
	return code == "tool_unavailable" || code == connectionErrSocketOccupied
}

func (app *application) reserveConnectionRecovery(targets []int, manual bool) error {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.connectionClosed || app.rootCtx.Err() != nil {
		return context.Canceled
	}
	if app.connectionRecoveryActive {
		return errConnectionRestarting
	}
	if !manual {
		now := app.nowTime()
		for _, target := range targets {
			s := &app.connectionServices[target]
			if !s.configRestart && (s.failures < 3 || isManualOnlyConnectionError(s.code) || now.Before(s.graceUntil) || now.Before(s.nextAttempt) || len(trimConnectionAttempts(s.attempts, now)) >= 3) {
				return errConnectionUnavailable
			}
		}
	}
	if app.connectionBusyUnsafe() {
		if !manual {
			for _, target := range targets {
				app.connectionServices[target].phase = "waiting_busy"
			}
		}
		return errDeviceBusy
	}
	app.connectionRecoveryActive = true
	app.connectionRecoveryWorkers.Add(1)
	for _, target := range targets {
		app.connectionServices[target].phase = "restarting"
	}
	return nil
}

func trimConnectionAttempts(attempts []time.Time, now time.Time) []time.Time {
	first := 0
	for first < len(attempts) && !attempts[first].After(now.Add(-15*time.Minute)) {
		first++
	}
	return append([]time.Time(nil), attempts[first:]...)
}

func (app *application) dueConnectionRecovery(now time.Time) []int {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.connectionClosed || app.connectionRecoveryActive || app.rootCtx.Err() != nil {
		return nil
	}
	var targets []int
	for _, target := range app.connectionTargets() {
		s := &app.connectionServices[target]
		s.attempts = trimConnectionAttempts(s.attempts, now)
		if s.configRestart {
			targets = append(targets, target)
			continue
		}
		if s.failures < 3 || isManualOnlyConnectionError(s.code) || now.Before(s.graceUntil) {
			continue
		}
		if len(s.attempts) >= 3 {
			s.phase = "manual_required"
			continue
		}
		if now.Before(s.nextAttempt) {
			s.phase = "backoff"
			continue
		}
		targets = append(targets, target)
	}
	return targets
}

func (app *application) connectionRecoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			targets := app.dueConnectionRecovery(now)
			if len(targets) > 0 {
				if err := app.reserveConnectionRecovery(targets, false); err == nil {
					_ = app.executeConnectionRecovery(ctx, targets, false)
				}
			}
			app.broadcastStatus()
		}
	}
}

// Wi-Fi 地址修改只登记待处理请求，不能从保存配置路径直接停止进程。
func (app *application) queueNetworkServiceRestart() {
	app.mu.Lock()
	app.connectionServices[connectionWiFi].configRestart = true
	if !app.connectionRecoveryActive {
		app.connectionServices[connectionWiFi].phase = "waiting_busy"
	}
	app.mu.Unlock()
	app.broadcastStatus()
}

func (app *application) executeConnectionRecovery(ctx context.Context, targets []int, manual bool) (retErr error) {
	defer app.connectionRecoveryWorkers.Done()
	defer func() {
		app.mu.Lock()
		app.connectionRecoveryActive = false
		app.mu.Unlock()
		app.broadcastStatus()
	}()
	app.broadcastStatus()
	for _, target := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		app.mu.RLock()
		configRestart := app.connectionServices[target].configRestart
		app.mu.RUnlock()
		// 自动恢复先复核，忙期间服务自行恢复时不消耗额度。
		if !manual && !configRestart {
			result := app.scanConnection(ctx, target, true)
			if isManualOnlyConnectionError(result.code) {
				app.mu.Lock()
				app.connectionServices[target].phase = "manual_required"
				app.mu.Unlock()
				retErr = result.err
				continue
			}
			if result.err == nil {
				app.mu.Lock()
				app.connectionServices[target].phase = "idle"
				app.mu.Unlock()
				continue
			}
		}
		app.mu.Lock()
		s := &app.connectionServices[target]
		minimumGeneration := s.generation + 1
		s.configRestart = false
		if !manual {
			s.attempts = append(trimConnectionAttempts(s.attempts, app.nowTime()), app.nowTime())
		}
		app.mu.Unlock()
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connection.recovery_started backend=%d manual=%t", target, manual))
		var err error
		if target == connectionUSB {
			err = app.restartUSBMuxDProcess()
		} else {
			err = app.restartNetmuxdProcess()
		}
		if err == nil {
			verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = app.verifyConnectionService(verifyCtx, target, minimumGeneration)
			cancel()
		}
		app.mu.Lock()
		s = &app.connectionServices[target]
		if err == nil && target == connectionUSB && app.usbMuxConflict {
			err = errUSBMuxSocketOccupied
		}
		if err == nil {
			s.phase, s.code, s.failures = "idle", "", 0
			s.nextAttempt = time.Time{}
			app.requestConnectionRefreshUnsafe()
		} else if errors.Is(err, errUSBMuxdStopping) {
			// 自家旧 usbmuxd 停止超时仍在退出中：保留可重试退避态，不消耗 15 分钟自动恢复额度，也不误判 manual_required。
			if !manual && len(s.attempts) > 0 {
				s.attempts = s.attempts[:len(s.attempts)-1]
			}
			s.health, s.phase, s.code = "unhealthy", "backoff", "service_stopping"
			s.nextAttempt = app.nowTime().Add(10 * time.Second)
			retErr = err
		} else {
			s.health, s.phase = "unhealthy", "backoff"
			if !isManualOnlyConnectionError(s.code) {
				s.code = "recovery_failed"
			}
			if s.failures < 3 {
				s.failures = 3
			}
			if s.code == connectionErrSocketOccupied {
				s.phase = "manual_required"
				s.nextAttempt = time.Time{}
			} else {
				delay := 30 * time.Second
				if s.backoff > 0 {
					delay = 2 * time.Minute
				}
				s.backoff++
				s.nextAttempt = app.nowTime().Add(delay)
				if len(s.attempts) >= 3 || isManualOnlyConnectionError(s.code) {
					s.phase = "manual_required"
				}
			}
			retErr = err
		}
		app.mu.Unlock()
		if err != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connection.recovery_failed backend=%d", target))
		} else {
			app.addInfoLog("SYSTEM", fmt.Sprintf("event=connection.recovery_verified backend=%d", target))
		}
	}
	return retErr
}

func (app *application) verifyConnectionService(ctx context.Context, target int, minimumGeneration uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := app.scanConnection(ctx, target, true)
		if result.err == nil {
			app.mu.RLock()
			current := result.generation >= minimumGeneration && result.generation == app.connectionServices[target].generation
			app.mu.RUnlock()
			if current {
				return nil
			}
		}
		if isManualOnlyConnectionError(result.code) {
			return result.err
		}
		if !sleepOrDone(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// 独立于 supervisor 的生命周期编号，覆盖监督循环内部每次物理进程启动。
func (app *application) connectionProcessStarted(target int) {
	app.connectionProcessStartedWithOptions(target, 0, false)
}

func (app *application) connectionUSBProcessStarted(pid int) {
	app.connectionProcessStartedWithOptions(connectionUSB, pid, false)
}

func (app *application) connectionUSBProcessStartedAfterCrash(pid int) {
	app.connectionProcessStartedWithOptions(connectionUSB, pid, true)
}

func (app *application) connectionProcessStartedWithOptions(target int, pid int, preserveFailureState bool) {
	app.mu.Lock()
	s := &app.connectionServices[target]
	s.generation++
	s.healthySince = time.Time{}
	if !preserveFailureState || s.failures == 0 {
		s.graceUntil = app.nowTime().Add(connectionStartupGrace)
		s.failures = 0
		s.health = "unknown"
	}
	if target == connectionUSB {
		app.usbMuxProcessUp = true
		app.usbMuxChildPID = pid
		app.usbPairingRetry = make(map[string]usbPairingRetryState)
	}
	app.connectionRevision++
	app.requestConnectionRefreshUnsafe()
	for udid, d := range app.devices {
		logical := connectionUSB
		if d.remoteConnection {
			logical = connectionRemote
		} else if isNetworkConnection(d.Connection) {
			logical = connectionWiFi
		}
		if logical == target {
			d.PresenceUnknown = true
			delete(app.devicePresenceMissingSince, udid)
			delete(app.deviceOfflineSince, udid)
		}
		// 页面可能已切换为 USB，但在途 Wi-Fi 命令仍属于网络服务。
		if command := app.activeDeviceCommands[udid]; command != nil && command.connection == connectTypeNetwork && target == connectionWiFi {
			delete(app.deviceOfflineSince, udid)
		}
	}
	app.mu.Unlock()
}

// recordConnectionProcessFailure 在受监督守护进程启动失败、意外退出或停摆期扫描短路时
// 仅针对目标通道推进失败计数、健康状态（suspect -> unhealthy）、告警通知与 PresenceUnknown，
// 不触碰其他未扫描通道（Wi-Fi / 远端）的在线状态。
func (app *application) recordConnectionProcessFailure(target int, code string) connectionScan {
	now := app.nowTime()
	if app.rootCtx.Err() != nil {
		return connectionScan{err: context.Canceled, code: code, completed: now}
	}
	app.connectionPublishMu.Lock()
	app.mu.Lock()
	s := &app.connectionServices[target]
	previous := s.health
	s.sequence++
	result := connectionScan{
		err:        errConnectionUnavailable,
		code:       code,
		sequence:   s.sequence,
		generation: s.generation,
		completed:  now,
	}
	s.scan = result
	s.failures++
	s.healthySince = time.Time{}
	s.code = code
	s.health = "suspect"
	if s.failures >= 3 {
		s.health = "unhealthy"
	}
	notifyFailure := target != connectionRemote &&
		s.failures >= 3 && !now.Before(s.graceUntil) && !s.notified
	if notifyFailure {
		s.notified = true
	}
	app.connectionRevision++
	for udid, d := range app.devices {
		logical := connectionUSB
		if d.remoteConnection {
			logical = connectionRemote
		} else if isNetworkConnection(d.Connection) {
			logical = connectionWiFi
		}
		if logical == target {
			d.PresenceUnknown = true
			delete(app.devicePresenceMissingSince, udid)
			delete(app.deviceOfflineSince, udid)
		}
	}
	app.mu.Unlock()
	app.connectionPublishMu.Unlock()

	if notifyFailure {
		name := "USB"
		if target == connectionWiFi {
			name = "Wi-Fi"
		}
		app.notifySystemEvent("connection_service_unavailable", map[string]string{"backend": name})
	}
	if previous != "suspect" && previous != "unhealthy" {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connection.query_failed backend=%d generation=%d scan=%d code=%s", target, result.generation, result.sequence, result.code))
	}
	app.broadcastStatus()
	return result
}

// connectionProcessExited 在受监督守护进程退出后立即作废对应通道代次与在线状态，
// 防止退避等待或停止窗口内业务命令与枚举误访问失效或被外部接管的 socket。
func (app *application) connectionProcessExited(target int) {
	app.mu.Lock()
	s := &app.connectionServices[target]
	s.generation++
	s.healthySince = time.Time{}
	if target == connectionUSB {
		app.usbMuxProcessUp = false
		app.usbMuxChildPID = 0
	}
	app.connectionRevision++
	for udid, d := range app.devices {
		logical := connectionUSB
		if d.remoteConnection {
			logical = connectionRemote
		} else if isNetworkConnection(d.Connection) {
			logical = connectionWiFi
		}
		if logical == target {
			d.PresenceUnknown = true
			delete(app.devicePresenceMissingSince, udid)
			delete(app.deviceOfflineSince, udid)
		}
	}
	app.mu.Unlock()
}

func (app *application) restartConnectionsSync(targets []int) error {
	app.muxRestartMu.Lock()
	defer app.muxRestartMu.Unlock()
	if err := app.reserveConnectionRecovery(targets, true); err != nil {
		return err
	}
	return app.executeConnectionRecovery(app.rootCtx, targets, true)
}

func (app *application) RestartUSBMuxD() error {
	if app.effectiveUSBMode() != usbModeLocal {
		return nil
	}
	return app.restartConnectionsSync([]int{connectionUSB})
}
func (app *application) RestartNetmuxd() {
	if err := app.restartConnectionsSync([]int{connectionWiFi}); err != nil && !errors.Is(err, context.Canceled) {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connection.recovery_failed error=%v", err))
	}
}

func (app *application) connectionEpochUnsafe(d *device) uint64 {
	logical := connectionUSB
	if d != nil && d.remoteConnection {
		logical = connectionRemote
	} else if d != nil && isNetworkConnection(d.Connection) {
		logical = connectionWiFi
	}
	return app.connectionServices[logical].generation
}
func (app *application) connectionEpoch(d *device) uint64 {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.connectionEpochUnsafe(d)
}
func (app *application) pairingStatePublisher(d *device) func(string, string, string, string) bool {
	return app.pairingPublisher(d, false)
}

func (app *application) pairingPublisher(d *device, automatic bool) func(string, string, string, string) bool {
	pub, _ := app.pairingPublisherWithCheck(d, automatic)
	return pub
}

func (app *application) pairingPublisherWithCheck(d *device, automatic bool) (func(string, string, string, string) bool, uint64) {
	app.mu.Lock()
	epoch := app.connectionEpochUnsafe(d)
	app.pairingCheckSequence++
	check := app.pairingCheckSequence
	state := app.deviceOperationStates[d.UDID]
	state.pairingCheck = check
	app.deviceOperationStates[d.UDID] = state
	app.mu.Unlock()
	return func(udid, stateCode, code, message string) bool {
		app.mu.Lock()
		current := app.devices[udid]
		state := app.deviceOperationStates[udid]
		if state.pairingCheck != check || app.connectionEpochUnsafe(d) != epoch || app.deviceRemovalBlockedUnsafe(udid) != nil ||
			(current != nil && (current.Connection != d.Connection || current.remoteConnection != d.remoteConnection || current.PresenceUnknown)) ||
			(automatic && (current == nil || !current.IsOnline || app.connectionAdmissionUnsafe(current) != nil)) {
			reverted := false
			// 终态写入被通道切换/换代/PresenceUnknown 拒绝且尚无更新检查接管时，
			// 将仍停留在本轮的 checking/waiting_for_trust 回退为 unknown，避免界面与单飞状态永久卡死。
			if stateCode != pairingStateChecking && state.pairingCheck == check &&
				(state.PairingState == pairingStateChecking || state.PairingState == pairingStateWaitingForTrust) {
				state.PairingState = pairingStateUnknown
				app.deviceOperationStates[udid] = state
				reverted = true
			}
			app.mu.Unlock()
			if reverted {
				app.broadcastStatus()
			}
			return false
		}
		state.PairingState = stateCode
		if stateCode == pairingStatePaired {
			state.pairingAlert = pairingAlertState{}
		}
		if stateCode != pairingStateChecking {
			state.PairingErrorCode, state.PairingError = code, message
		}
		var notification *notificationMessage
		if automatic {
			notification = app.pairingNotificationUnsafe(d, &state, app.nowTime())
		}
		app.deviceOperationStates[udid] = state
		app.mu.Unlock()
		if notification != nil {
			if manager := app.notificationManagerSnapshot(); manager != nil {
				manager.Send(notification)
			}
		}
		app.broadcastStatus()
		return true
	}, check
}

func (app *application) requestConnectionRefreshUnsafe() {
	app.connectionRefreshPending = true
	app.connectionRefreshRevision++
}

// 注册成功可能晚于恢复刷新；通过序号防止旧刷新吞掉新的配对请求。
func (app *application) requestConnectionRefresh() {
	app.mu.Lock()
	app.requestConnectionRefreshUnsafe()
	app.mu.Unlock()
}

// 完整恢复顺序为注册重放 -> 枚举 -> 配对。失败、换代或新请求保留待刷新状态。
func (app *application) refreshRecoveredConnections() {
	release, err := app.beginConnectionTask(nil)
	if err != nil {
		return
	}
	defer release()
	app.mu.RLock()
	epochs := [2]uint64{app.connectionServices[0].generation, app.connectionServices[1].generation}
	revision := app.connectionRefreshRevision
	app.mu.RUnlock()
	app.replayAddDevice()
	if err := app.refreshDevices(true); err != nil {
		return
	}
	app.mu.Lock()
	// 重放期间新注册也保留下一轮请求：随后枚举可能复用注册前启动的查询。
	if revision == app.connectionRefreshRevision && epochs == [2]uint64{app.connectionServices[0].generation, app.connectionServices[1].generation} {
		app.connectionRefreshPending = false
	}
	app.mu.Unlock()
}
