package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"iosbackup/internal/connector"
	"iosbackup/internal/i18n"
)

type pairingFailure struct {
	code, message string
}

type pairingAlertState struct {
	since    time.Time
	failures int
	notified bool
}

type usbPairingRetryState struct {
	code        string
	attempts    int
	nextAttempt time.Time
}

var defaultUSBPairingRetryBackoffs = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	120 * time.Second,
}

func isLocalUSBDevice(d *device) bool {
	return d != nil && !d.remoteConnection && !isNetworkConnection(d.Connection)
}

func isTransientLocalUSBPairingError(code string) bool {
	switch code {
	case "connection_timeout", "connection_unavailable", "pair_validation_failed", "device_locked", "device_unavailable":
		return true
	default:
		return false
	}
}

func (app *application) usbPairingBackoffs() []time.Duration {
	if len(app.usbPairingRetryBackoffs) > 0 {
		return app.usbPairingRetryBackoffs
	}
	return defaultUSBPairingRetryBackoffs
}

// 调用者持有 app.mu。只对到期自动备份的明确配对失效累计证据。
func (app *application) pairingNotificationUnsafe(d *device, state *deviceOperationState, now time.Time) *notificationMessage {
	alert := &state.pairingAlert
	config := app.configs[d.UDID]
	if config == nil || !config.AutoBackupEnabled || config.RemovedAt != nil {
		*alert = pairingAlertState{}
		return nil
	}
	if state.PairingState == pairingStateChecking {
		return nil
	}
	if state.PairingErrorCode != "pairing_required" {
		alert.since, alert.failures = time.Time{}, 0
		return nil
	}
	if alert.since.IsZero() {
		alert.since = now
	}
	if alert.failures < 3 {
		alert.failures++
	}
	if alert.notified || alert.failures < 3 || now.Sub(alert.since) < 5*time.Minute || app.backupInProgress[d.UDID] {
		return nil
	}
	alert.notified = true
	name := d.Name
	if name == "" {
		name = config.Name
	}
	return &notificationMessage{
		Type: notificationSystemError, Level: notificationLevelWarning,
		EventCode:  "pairing_required",
		DeviceName: name, DeviceUDID: d.UDID,
	}
}

func (app *application) checkAutomaticBackupPairing(d *device) bool {
	release, err := app.beginConnectionTask(d)
	if err != nil {
		return false
	}
	defer release()
	epoch := app.connectionEpoch(d)
	state, _ := app.attemptPairingInTask(d, app.pairingPublisher(d, true), false)
	app.mu.RLock()
	defer app.mu.RUnlock()
	current := app.devices[d.UDID]
	return state == pairingStatePaired && app.connectionEpochUnsafe(d) == epoch &&
		app.deviceOperationStates[d.UDID].PairingState == pairingStatePaired &&
		app.connectionAdmissionUnsafe(d) == nil && app.deviceRemovalBlockedUnsafe(d.UDID) == nil &&
		current != nil && current.IsOnline && !current.PresenceUnknown && current.Connection == d.Connection && current.remoteConnection == d.remoteConnection
}

// 校验失败不等于未配对；只有工具明确确认信任记录无效时才允许 USB pair。
func classifyPairingFailure(output []byte, err error, validating bool) pairingFailure {
	text := strings.ToLower(strings.TrimSpace(string(output)))
	if text == "" && err != nil {
		text = strings.ToLower(err.Error())
	}
	switch {
	case strings.Contains(text, "no device found"):
		return pairingFailure{"device_unavailable", "当前连接中找不到设备，请确认设备连接后重试。"}
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(text, "timed out"), strings.Contains(text, "timeout"):
		return pairingFailure{"connection_timeout", "设备连接超时，请稍后重试。"}
	case strings.Contains(text, "passcode is set"):
		return pairingFailure{"device_locked", "设备已锁定。请解锁设备并输入锁屏密码，然后重试。"}
	case strings.Contains(text, "please accept the trust dialog"):
		return pairingFailure{"trust_required", "请在设备上点击“信任此电脑”并输入设备锁屏密码"}
	case strings.Contains(text, "denied the trust dialog"):
		return pairingFailure{"trust_denied", "设备拒绝了信任请求。请通过 USB 连接设备，解锁后重新确认信任。"}
	case strings.Contains(text, "pairing is not possible over this connection"):
		return pairingFailure{"pairing_not_supported", "当前连接不支持配对。如需重新配对，请通过 USB 连接设备并确认信任。"}
	case strings.Contains(text, "not paired"), strings.Contains(text, "invalid host id"), strings.Contains(text, "invalidhostid"):
		return pairingFailure{"pairing_required", "设备需要重新配对。请通过 USB 连接设备，解锁并确认“信任此电脑”。"}
	case strings.Contains(text, "could not connect"), strings.Contains(text, "connection refused"), strings.Contains(text, "connection reset"), errors.Is(err, errConnectionUnavailable), errors.Is(err, errConnectionRestarting):
		return pairingFailure{"connection_unavailable", "暂时无法连接设备，请检查连接状态后重试。"}
	}
	if validating {
		return pairingFailure{"pair_validation_failed", "暂时无法验证设备配对状态，请稍后重试或查看日志。"}
	}
	return pairingFailure{"pair_failed", "配对失败。请确认设备已解锁并保持 USB 连接，然后重试。"}
}

// pairDevice 的结果写入结构化状态，由 /api/events 发布，不因单次失败推送通知。
func (app *application) pairDevice(device *device) {
	release, err := app.beginConnectionTask(device)
	if err != nil {
		return
	}
	defer release()
	app.pairDeviceInTask(device)
}

func (app *application) pairDeviceInTask(device *device) string {
	state, _, _ := app.pairDeviceInTaskWithOptions(device, true)
	return state
}

func (app *application) pairDeviceInTaskWithOptions(device *device, allowPair bool) (string, string, uint64) {
	if device == nil || device.UDID == "" || app.deviceRemovalBlock(device.UDID) != nil {
		return "", "", 0
	}
	setState, check := app.pairingPublisherWithCheck(device, false)
	setState(device.UDID, pairingStateChecking, "", "")
	state, errCode := app.attemptPairingInTask(device, setState, allowPair)
	if state == "" {
		app.revertStuckPairingState(device.UDID, check)
		return "", "", check
	}
	if state == pairingStateWaitingForTrust {
		app.startRetryPairAfterTrust(device.UDID)
		return state, errCode, check
	}
	if device.remoteConnection {
		if state == pairingStatePaired {
			app.completeConnectorPairing(device)
		} else if state == pairingStateFailed {
			app.failConnectorPairing(device, errCode)
		}
	}
	return state, errCode, check
}

func (app *application) revertStuckPairingState(udid string, check uint64) {
	if app.rootCtx.Err() != nil {
		return
	}
	reverted := false
	app.mu.Lock()
	st := app.deviceOperationStates[udid]
	if (st.PairingState == pairingStateChecking || st.PairingState == pairingStateWaitingForTrust) &&
		(check == 0 || st.pairingCheck == check) {
		st.PairingState = pairingStateUnknown
		app.deviceOperationStates[udid] = st
		reverted = true
	}
	app.mu.Unlock()
	if reverted {
		app.broadcastStatus()
	}
}

func (app *application) completeConnectorPairing(device *device) {
	if app.connector == nil {
		return
	}
	marked := app.connector.MarkPaired(device.UDID)
	if marked {
		app.addInfoLog(device.UDID, "event=connector.pairing_completed")
	}
	wifiEnabled := app.enableConnectorWiFiSync(device)
	app.requestConnectorPairRecords()
	// 仅在首次配对完成或本次新开启 Wi-Fi 同步时请求一轮刷新，避免例行 RefreshDevices 再次校验时循环递增刷新序号。
	if marked || wifiEnabled {
		app.requestConnectionRefresh()
	}
	app.broadcastStatus()
}

func (app *application) failConnectorPairing(device *device, code string) {
	if app.connector == nil || device == nil || !device.remoteConnection {
		return
	}
	i18nCode := pairingFailureToI18nCode(code)
	if tunnel, ok := app.connector.FailActiveTunnel(i18nCode, ""); ok {
		app.broadcastStatus()
		if tunnel != nil {
			_ = tunnel.WriteClose(1000, i18nCode)
			_ = tunnel.Close()
		}
	}
}

func pairingFailureToI18nCode(code string) string {
	switch code {
	case "device_unavailable":
		return i18n.DeviceUnavailable
	case "connection_timeout":
		return i18n.ConnectionTimeout
	case "device_locked":
		return i18n.DeviceLocked
	case "trust_denied":
		return i18n.TrustDenied
	case "pairing_not_supported":
		return i18n.PairingNotSupported
	case "pairing_required":
		return i18n.PairingRequired
	case "connection_unavailable":
		return i18n.ConnectionUnavailable
	case "pair_validation_failed":
		return i18n.PairValidationFailed
	case "pair_timeout":
		return i18n.PairTimeout
	default:
		return i18n.PairFailed
	}
}

// 一次校验/配对流程，供手动操作和信任重试共用。网络连接始终只校验。
// 本地 USB 设备仅在 local 模式允许发起 idevicepair pair；external 模式下由宿主机托管 usbmuxd/lockdown，
// 热插拔/刷新/手动配对均只执行只读 validate；远程连接器设备（remoteConnection=true）继续保留隧道配对能力。
func (app *application) attemptPairingInTask(device *device, setState func(string, string, string, string) bool, allowPair bool) (string, string) {
	output, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdevicePair, "validate")
	if err == nil {
		if !setState(device.UDID, pairingStatePaired, "", "") {
			return "", ""
		}
		return pairingStatePaired, ""
	}
	if errors.Is(err, context.Canceled) || app.rootCtx.Err() != nil {
		return "", ""
	}
	failure := classifyPairingFailure(output, err, true)
	if !allowPair || device.Connection != connectionTypeDesc(connectTypeUSB) || (!device.remoteConnection && app.effectiveUSBMode() != usbModeLocal) || failure.code != "pairing_required" {
		return app.publishPairingFailure(device, setState, failure, output, err)
	}

	app.addInfoLog(device.UDID, "event=pairing.started transport=usb")
	output, err = app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdevicePair, "pair")
	if errors.Is(err, context.Canceled) || app.rootCtx.Err() != nil {
		return "", ""
	}
	if err != nil && !strings.Contains(strings.ToLower(string(output)), "already paired") {
		return app.publishPairingFailure(device, setState, classifyPairingFailure(output, err, false), output, err)
	}

	// pair 成功或声称 already paired 都必须再 validate，不能提前清除错误。
	output, err = app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdevicePair, "validate")
	if err != nil {
		if errors.Is(err, context.Canceled) || app.rootCtx.Err() != nil {
			return "", ""
		}
		return app.publishPairingFailure(device, setState, classifyPairingFailure(output, err, true), output, err)
	}
	app.addInfoLog(device.UDID, "event=pairing.validated")
	if !setState(device.UDID, pairingStatePaired, "", "") {
		return "", ""
	}
	return pairingStatePaired, ""
}

func (app *application) publishPairingFailure(device *device, setState func(string, string, string, string) bool, failure pairingFailure, output []byte, err error) (string, string) {
	detail := strings.TrimSpace(string(output))
	if detail == "" && err != nil {
		detail = err.Error()
	}
	app.addWarnLog(device.UDID, fmt.Sprintf("event=pairing.check_failed code=%s detail=%s", failure.code, detail))
	state := pairingStateFailed
	if failure.code == "trust_required" {
		state = pairingStateWaitingForTrust
	}
	if !setState(device.UDID, state, failure.code, failure.message) {
		return "", ""
	}
	return state, failure.code
}

func (app *application) startRetryPairAfterTrust(udid string) {
	app.mu.Lock()
	if app.usbTrustRetryInFlight == nil {
		app.usbTrustRetryInFlight = make(map[string]bool)
	}
	if app.usbTrustRetryInFlight[udid] {
		app.mu.Unlock()
		return
	}
	app.usbTrustRetryInFlight[udid] = true
	app.mu.Unlock()
	go app.retryPairAfterTrust(udid)
}

func (app *application) retryPairAfterTrust(udid string) {
	app.retryPairAfterTrustWithSchedule(udid, 10*time.Second, 6)
}

func (app *application) retryPairAfterTrustWithSchedule(udid string, interval time.Duration, maxRetries int) {
	app.mu.Lock()
	if app.usbTrustRetryInFlight == nil {
		app.usbTrustRetryInFlight = make(map[string]bool)
	}
	app.usbTrustRetryInFlight[udid] = true
	device := cloneDevice(app.devices[udid])
	usbGen := app.connectionServices[connectionUSB].generation
	app.mu.Unlock()

	var check uint64
	completed := false
	defer func() {
		reverted := false
		app.mu.Lock()
		delete(app.usbTrustRetryInFlight, udid)
		if !completed && app.rootCtx.Err() == nil {
			st := app.deviceOperationStates[udid]
			if st.PairingState == pairingStateWaitingForTrust && (check == 0 || st.pairingCheck == check) {
				st.PairingState = pairingStateUnknown
				app.deviceOperationStates[udid] = st
				reverted = true
			}
		}
		app.mu.Unlock()
		if reverted {
			app.broadcastStatus()
		}
	}()

	if device == nil {
		return
	}
	epoch := app.connectionEpoch(device)
	var setState func(string, string, string, string) bool
	setState, check = app.pairingPublisherWithCheck(device, false)
	for i := 0; i < maxRetries; i++ {
		if !sleepOrDone(app.rootCtx, interval) || app.connectionEpoch(device) != epoch {
			return
		}
		// 仅在单次重试探测期间持有 connection task，等待间隔内释放以免阻塞自动恢复或手动重启。
		release, err := app.beginConnectionTask(device)
		if err != nil {
			return
		}
		state, errCode := app.attemptPairingInTask(device, setState, true)
		if state != pairingStateWaitingForTrust {
			if state == "" {
				release()
				return
			}
			completed = true
			if isLocalUSBDevice(device) {
				app.recordLocalUSBPairingOutcome(udid, state, errCode, usbGen)
			}
			if state == pairingStatePaired {
				nameRead := app.getDeviceInfoInTask(device)
				app.applyDeviceDetailsUpdate(*device, nameRead, 0, false, epoch)
			}
			if device.remoteConnection {
				if state == pairingStatePaired {
					app.completeConnectorPairing(device)
				} else if state == pairingStateFailed {
					app.failConnectorPairing(device, errCode)
				}
			}
			release()
			return
		}
		release()
	}
	completed = true
	if setState(udid, pairingStateFailed, "pair_timeout", "等待设备确认信任超时，请确认后重试") && isLocalUSBDevice(device) {
		app.recordLocalUSBPairingOutcome(udid, pairingStateFailed, "pair_timeout", usbGen)
	}
	if device.remoteConnection {
		app.failConnectorPairing(device, "pair_timeout")
	}
}

func (app *application) enableConnectorWiFiSync(device *device) bool {
	if device == nil || !device.remoteConnection || !device.IsOnline {
		return false
	}
	app.mu.Lock()
	if app.wifiSyncAttempted == nil {
		app.wifiSyncAttempted = make(map[string]bool)
	}
	if app.wifiSyncAttempted[device.UDID] {
		app.mu.Unlock()
		return false
	}
	app.wifiSyncAttempted[device.UDID] = true
	app.mu.Unlock()
	out, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdeviceWiFiSync, "on")
	output := strings.TrimSpace(string(out))
	if err != nil {
		app.mu.Lock()
		delete(app.wifiSyncAttempted, device.UDID)
		app.mu.Unlock()
		app.addWarnLog(device.UDID, fmt.Sprintf("event=connector.wifi_sync_enable_failed error=%v output=%q", err, output))
		return false
	}
	app.addInfoLog(device.UDID, fmt.Sprintf("event=connector.wifi_sync_enabled state=%s", output))
	return true
}

func (app *application) retryConnectorWiFiSync() {
	app.mu.RLock()
	var pending []*device
	for udid, d := range app.devices {
		if d == nil || !d.remoteConnection || !d.IsOnline || app.wifiSyncAttempted[udid] {
			continue
		}
		if app.deviceOperationStates[udid].PairingState != pairingStatePaired {
			continue
		}
		pending = append(pending, cloneDevice(d))
	}
	app.mu.RUnlock()
	for _, d := range pending {
		app.enableConnectorWiFiSync(d)
	}
}

func (app *application) resetConnectorWiFiSyncAttempts() {
	app.mu.Lock()
	app.wifiSyncAttempted = make(map[string]bool)
	app.mu.Unlock()
}

func (app *application) scheduleRemotePairing(force bool) {
	if !app.remotePairingMu.TryLock() {
		return
	}
	connectorAwaitingPair := false
	if app.connector != nil {
		if snap := app.connector.Snapshot(app.nowTime()); snap != nil && snap.State == connector.StateConnected {
			connectorAwaitingPair = true
		}
	}
	app.mu.RLock()
	need := false
	for udid, d := range app.devices {
		if d == nil || !d.remoteConnection || !d.IsOnline || d.PresenceUnknown {
			continue
		}
		if force || connectorAwaitingPair {
			need = true
			break
		}
		state := app.deviceOperationStates[udid].PairingState
		if state == "" || state == pairingStateUnknown {
			need = true
			break
		}
	}
	app.mu.RUnlock()
	if !need {
		app.remotePairingMu.Unlock()
		return
	}
	go func() {
		defer app.remotePairingMu.Unlock()
		app.pairRemoteDevices()
	}()
}

func (app *application) pairRemoteDevices() {
	app.mu.RLock()
	gen := app.deviceRefreshGeneration
	var queue []device
	for _, d := range app.devices {
		if d.remoteConnection && d.IsOnline && !d.PresenceUnknown {
			queue = append(queue, *d)
		}
	}
	app.mu.RUnlock()
	for _, d := range queue {
		app.pairDeviceAndUpdateInfo(d, gen)
	}
}

// acquireLocalUSBPairingSlotUnsafe 按 UDID 申请本地 USB 单飞槽位，并同步将状态置为 checking
// （保留既有错误码）以阻止并发 refreshDetails 在 goroutine 调度前抢跑 ideviceinfo。
// 调用者必须持有 app.mu。
func (app *application) acquireLocalUSBPairingSlotUnsafe(udid string) (bool, uint64) {
	if app.usbPairingInFlight == nil {
		app.usbPairingInFlight = make(map[string]bool)
	}
	if app.usbPairingInFlight[udid] || app.usbTrustRetryInFlight[udid] {
		return false, 0
	}
	app.usbPairingInFlight[udid] = true
	st := app.deviceOperationStates[udid]
	st.PairingState = pairingStateChecking
	app.deviceOperationStates[udid] = st
	return true, app.connectionServices[connectionUSB].generation
}

func (app *application) releaseLocalUSBPairingSlot(udid string, check uint64) {
	reverted := false
	app.mu.Lock()
	delete(app.usbPairingInFlight, udid)
	if app.rootCtx.Err() == nil {
		st := app.deviceOperationStates[udid]
		if st.PairingState == pairingStateChecking && (check == 0 || st.pairingCheck == check) {
			st.PairingState = pairingStateUnknown
			app.deviceOperationStates[udid] = st
			reverted = true
		}
	}
	app.mu.Unlock()
	if reverted {
		app.broadcastStatus()
	}
}

func (app *application) recordLocalUSBPairingOutcome(udid, state, errCode string, usbGen uint64) {
	app.mu.Lock()
	defer app.mu.Unlock()
	if state != "" {
		if app.usbPairingCheckedGen == nil {
			app.usbPairingCheckedGen = make(map[string]uint64)
		}
		app.usbPairingCheckedGen[udid] = usbGen
	}
	if state == pairingStatePaired {
		delete(app.usbPairingRetry, udid)
		return
	}
	if state == pairingStateFailed && isTransientLocalUSBPairingError(errCode) {
		if app.usbPairingRetry == nil {
			app.usbPairingRetry = make(map[string]usbPairingRetryState)
		}
		retry := app.usbPairingRetry[udid]
		retry.code = errCode
		backoffs := app.usbPairingBackoffs()
		if retry.attempts < len(backoffs) {
			retry.nextAttempt = app.nowTime().Add(backoffs[retry.attempts])
			retry.attempts++
		} else {
			retry.nextAttempt = time.Time{}
		}
		app.usbPairingRetry[udid] = retry
		return
	}
	if state == pairingStateFailed || state == pairingStateWaitingForTrust {
		delete(app.usbPairingRetry, udid)
	}
}

func (app *application) runLocalUSBPairingInTask(dev device, generation uint64, allowPair bool, skipIfCheckedInGen bool) {
	app.mu.Lock()
	if app.deviceRemovalBlockedUnsafe(dev.UDID) != nil {
		app.mu.Unlock()
		return
	}
	usbGen := app.connectionServices[connectionUSB].generation
	if skipIfCheckedInGen {
		st := app.deviceOperationStates[dev.UDID].PairingState
		if checkedGen, checked := app.usbPairingCheckedGen[dev.UDID]; checked && checkedGen == usbGen && st != "" && st != pairingStateUnknown {
			app.mu.Unlock()
			return
		}
	} else {
		delete(app.usbPairingRetry, dev.UDID)
	}
	acquired, acquiredGen := app.acquireLocalUSBPairingSlotUnsafe(dev.UDID)
	app.mu.Unlock()
	if !acquired {
		return
	}
	app.finishAcquiredLocalUSBPairingInTask(dev, generation, acquiredGen, allowPair)
}

func (app *application) finishAcquiredLocalUSBPairingInTask(dev device, generation uint64, usbGen uint64, allowPair bool) {
	var check uint64
	defer func() {
		app.releaseLocalUSBPairingSlot(dev.UDID, check)
	}()
	epoch := app.connectionEpoch(&dev)
	app.mu.RLock()
	blocked := app.deviceRemovalBlockedUnsafe(dev.UDID) != nil
	app.mu.RUnlock()
	if blocked {
		return
	}
	state, errCode, issuedCheck := app.pairDeviceInTaskWithOptions(&dev, allowPair)
	check = issuedCheck
	if state != "" {
		app.recordLocalUSBPairingOutcome(dev.UDID, state, errCode, usbGen)
	}
	if state != pairingStatePaired {
		return
	}
	nameRead := app.getDeviceInfoInTask(&dev)
	app.applyDeviceDetailsUpdate(dev, nameRead, generation, true, epoch)
}

// scheduleLocalUSBPairing 按 UDID 单飞触发本地 USB 设备的配对校验/首次配对流程，
// 供热插拔轮询在设备新上线（或尚未完成校验）时统一由 Go 侧掌控配对状态机。
func (app *application) scheduleLocalUSBPairing(udids []string) {
	app.scheduleLocalUSBPairingWithMode(udids, true)
}

// scheduleLocalUSBValidation 仅对处于瞬时错误且退避到期的本地 USB 设备执行单飞 validate（不调用 pair）。
func (app *application) scheduleLocalUSBValidation(udids []string) {
	app.scheduleLocalUSBPairingWithMode(udids, false)
}

func (app *application) scheduleLocalUSBPairingWithMode(udids []string, allowPair bool) {
	now := app.nowTime()
	for _, udid := range udids {
		if udid == "" {
			continue
		}
		app.mu.Lock()
		d := app.devices[udid]
		eligible := d != nil && d.IsOnline && !d.PresenceUnknown &&
			isLocalUSBDevice(d) &&
			app.deviceRemovalBlockedUnsafe(udid) == nil
		if eligible && !allowPair {
			st := app.deviceOperationStates[udid]
			retry, hasRetry := app.usbPairingRetry[udid]
			eligible = st.PairingState == pairingStateFailed &&
				isTransientLocalUSBPairingError(st.PairingErrorCode) &&
				hasRetry && !retry.nextAttempt.IsZero() && !now.Before(retry.nextAttempt)
		}
		var devCopy device
		var gen uint64
		var usbGen uint64
		if eligible {
			var acquired bool
			acquired, usbGen = app.acquireLocalUSBPairingSlotUnsafe(udid)
			eligible = acquired
			if acquired {
				devCopy = *d
				gen = app.deviceRefreshGeneration
			}
		}
		app.mu.Unlock()
		if !eligible {
			continue
		}
		go func(dev device, refreshGen uint64, acquiredGen uint64) {
			release, err := app.beginConnectionTask(&dev)
			if err != nil {
				app.releaseLocalUSBPairingSlot(dev.UDID, 0)
				return
			}
			defer release()
			app.finishAcquiredLocalUSBPairingInTask(dev, refreshGen, acquiredGen, allowPair)
		}(devCopy, gen, usbGen)
	}
}
