package app

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"iosbackup/internal/i18n"
)

// knownName 只返回已保存或成功读取的名称，供配置持久化使用。
func (d *device) knownName() string {
	if d.nameIsFallback {
		return ""
	}
	return d.Name
}

// applyNameFallback 保留已知名称，其次使用配置中的名称，最后才显示 UDID。
func (d *device) applyNameFallback(savedName string) {
	if d.knownName() != "" {
		return
	}
	d.Name = savedName
	d.nameIsFallback = savedName == ""
	if d.nameIsFallback {
		d.Name = d.UDID
	}
}

// loadPairedDevices 从lockdown目录加载已配对的设备（不获取锁，假设调用者已持有锁）
func (app *application) loadPairedDevices() map[string]*device {
	pairedDevices := make(map[string]*device)
	lockdownDir := app.lockdownPath()

	// 读取lockdown目录
	files, err := os.ReadDir(lockdownDir)
	if err != nil {
		log.Printf("event=pairing.records_read_failed error=%v", err)
		return pairedDevices
	}

	for _, file := range files {
		name := file.Name()
		// 忽略点前缀临时文件、目录、非 .plist 文件与空文件，避免把残留临时文件扫成幽灵设备。
		if file.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".plist") {
			continue
		}
		info, infoErr := file.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		// 从文件名提取UDID（去掉.plist后缀）
		udid := strings.TrimSuffix(name, ".plist")

		if udid == "" || udid == "SystemConfiguration" {
			continue
		}

		// 创建离线设备
		device := &device{
			UDID:         udid,
			DeviceType:   "iPhone",
			Connection:   "offline",
			IsOnline:     false,
			BatteryLevel: 0,
			IsCharging:   false,
			LastBackup:   time.Time{}, // 零值时间
		}

		// 尝试从已有配置中获取设备名称
		if config, exists := app.configs[udid]; exists {
			device.Name = config.Name
			device.LastBackup = config.LastBackup
		}
		device.applyNameFallback("")

		pairedDevices[udid] = device
	}

	return pairedDevices
}

func connectionTypeDesc(connection string) string {
	switch connection {
	case connectTypeUSB:
		return connectTypeUSB
	case connectTypeNetwork:
		return connectTypeNetwork
	default:
		return "unknown"
	}
}

// connTypeFromDesc 保留内部调用名；连接值现在始终是机器码，不解析展示文案。
func connTypeFromDesc(desc string) string {
	if desc == connectTypeNetwork {
		return connectTypeNetwork
	}
	return connectTypeUSB
}

func isNetworkConnection(connectionDesc string) bool {
	return connectionDesc == connectTypeNetwork
}

// RefreshDevices 刷新设备列表
func (app *application) RefreshDevices() error {
	return app.refreshDevices(false)
}

// refreshDevices 刷新设备列表；recovery=true（连接恢复自动刷新）跳过同代次已校验过的本地 USB 设备，
// 防止启动/多后端异常时重复触发本地 USB 配对风暴。
func (app *application) refreshDevices(recovery bool) error {
	release, err := app.beginConnectionTask(nil)
	if err != nil {
		return err
	}
	defer release()
	app.mu.Lock()
	if len(app.backupInProgress) > 0 {
		app.mu.Unlock()
		return i18n.NewError(i18n.Busy, nil)
	}
	app.deviceRefreshGeneration++
	generation := app.deviceRefreshGeneration
	for udid, d := range app.loadPairedDevices() {
		if app.isDeviceRemovedUnsafe(udid) || app.deviceRemovalPending[udid] {
			continue
		}
		wasOnline := false
		if existing := app.devices[udid]; existing == nil {
			app.devices[udid] = d
		} else {
			wasOnline = existing.IsOnline
		}
		// 仅对离线且已有本地配对记录的设备展示已配对；在线设备将在下方经 idevicepair validate 实测确认。
		if !wasOnline {
			state := app.deviceOperationStates[udid]
			if state.PairingState == "" || state.PairingState == pairingStateUnknown {
				state.PairingState = pairingStatePaired
				app.deviceOperationStates[udid] = state
			}
		}
	}
	app.mu.Unlock()
	app.scanConnections(app.rootCtx)
	app.mu.RLock()
	var queue []device
	for _, d := range app.devices {
		if d.IsOnline && !d.PresenceUnknown {
			queue = append(queue, *d)
		}
	}
	app.mu.RUnlock()
	for _, d := range queue {
		if isLocalUSBDevice(&d) {
			allowPair := app.effectiveUSBMode() == usbModeLocal
			app.runLocalUSBPairingInTask(d, generation, allowPair, recovery)
			continue
		}
		app.pairDeviceAndUpdateInfoInTask(d, generation)
	}
	app.mu.RLock()
	_, _, valid := app.connectionListsUnsafe()
	usbDegraded := app.usbMuxConflict || app.effectiveUSBMode() == usbModeExternal
	app.mu.RUnlock()
	if (!valid[0] && !usbDegraded) || !valid[1] {
		return errConnectionUnavailable
	}
	return nil
}

// pairDeviceAndUpdateInfo 检查并配对设备，成功后更新设备信息和配置
func (app *application) pairDeviceAndUpdateInfo(device device, generation uint64) {
	release, err := app.beginConnectionTask(&device)
	if err != nil {
		return
	}
	defer release()
	app.pairDeviceAndUpdateInfoInTask(device, generation)
}

func (app *application) pairDeviceAndUpdateInfoInTask(device device, generation uint64) {
	epoch := app.connectionEpoch(&device)
	app.mu.RLock()
	blocked := app.deviceRemovalBlockedUnsafe(device.UDID) != nil
	app.mu.RUnlock()
	if blocked {
		return
	}
	// 先尝试配对；对本地 USB 设备，仅当确认 paired 后才执行需要加密会话的 ideviceinfo，
	// 避免锁屏/待信任期重复握手；Wi-Fi 与远端设备不发起配对，保留原有明细读取路径。
	if state := app.pairDeviceInTask(&device); isLocalUSBDevice(&device) && state != pairingStatePaired {
		return
	}

	// 配对完成后重新获取设备信息
	nameRead := app.getDeviceInfoInTask(&device)
	app.applyDeviceDetailsUpdate(device, nameRead, generation, true, epoch)
}

func (app *application) applyDeviceDetailsUpdate(device device, nameRead bool, generation uint64, checkGeneration bool, epoch uint64) {
	var needSaveConfig bool
	app.mu.Lock()
	genOK := !checkGeneration || app.deviceRefreshGeneration == generation
	if genOK && app.connectionEpochUnsafe(&device) == epoch {
		if current, exists := app.devices[device.UDID]; exists && current.Connection == device.Connection && current.remoteConnection == device.remoteConnection {
			current.Name = device.Name
			current.nameIsFallback = device.nameIsFallback
			current.DeviceType = device.DeviceType
			current.BatteryLevel = device.BatteryLevel
			current.IsCharging = device.IsCharging
		}
	}
	if config, exists := app.configs[device.UDID]; exists &&
		genOK && app.connectionEpochUnsafe(&device) == epoch &&
		config.RemovedAt == nil &&
		!app.deviceRemovalPending[device.UDID] {
		if name := device.knownName(); nameRead && name != "" && config.Name != name {
			config.Name = name
			needSaveConfig = true
		}
		if device.DeviceType != "" && config.DeviceType != device.DeviceType {
			config.DeviceType = device.DeviceType
			needSaveConfig = true
		}
	}
	app.mu.Unlock()

	// 在锁外保存配置和记录日志
	if needSaveConfig {
		app.saveConfigs()
		app.addLog(device.UDID, fmt.Sprintf("event=device.info_updated name=%s", device.Name))
	}
}

func (app *application) setPairingState(udid, stateCode, errorCode, message string) {
	app.mu.Lock()
	state := app.deviceOperationStates[udid]
	app.pairingCheckSequence++
	state.pairingCheck = app.pairingCheckSequence
	state.PairingState = stateCode
	if stateCode == pairingStatePaired {
		state.pairingAlert = pairingAlertState{}
	}
	if stateCode != pairingStateChecking {
		state.PairingErrorCode = errorCode
		state.PairingError = message
	}
	app.deviceOperationStates[udid] = state
	app.mu.Unlock()
	app.broadcastStatus()
}

// getDeviceInfo 获取设备详细信息（通过 runIdeviceCmd，自动注入 socket 和 -n）
func (app *application) getDeviceInfo(device *device) {
	release, err := app.beginConnectionTask(device)
	if err != nil {
		return
	}
	defer release()
	app.getDeviceInfoInTask(device)
}

// 返回本次是否成功读取非空名称，避免把旧缓存当作本次查询结果持久化。
func (app *application) getDeviceInfoInTask(device *device) bool {
	var nameRead bool
	// 获取设备名称（短命令）
	if output, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdeviceInfo, "-k", "DeviceName"); err == nil {
		deviceName := strings.TrimSpace(string(output))
		if deviceName != "" {
			if deviceName != device.Name {
				app.addDebugLog(device.UDID, fmt.Sprintf("event=device.name_read name=%s", deviceName))
			}
			device.Name = deviceName
			device.nameIsFallback = false
			nameRead = true
		} else {
			app.addDebugLog(device.UDID, "event=device.name_empty")
		}
	} else {
		app.addWarnLog(device.UDID, fmt.Sprintf("event=device.name_read_failed error=%v", err))
	}

	// 获取设备类型
	if output, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdeviceInfo, "-k", "ProductType"); err == nil {
		device.DeviceType = strings.TrimSpace(string(output))
	}

	// 获取电池信息（使用正确的 domain，不变）
	if output, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdeviceInfo, "-q", "com.apple.mobile.battery", "-k", "BatteryCurrentCapacity"); err == nil {
		if level, err := strconv.Atoi(strings.TrimSpace(string(output))); err == nil {
			device.BatteryLevel = level
		}
	}

	// 获取充电状态（使用正确的 domain，不变）
	if output, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, device, cmdIdeviceInfo, "-q", "com.apple.mobile.battery", "-k", "ExternalConnected"); err == nil {
		device.IsCharging = strings.TrimSpace(string(output)) == "true"
	}

	// 默认值
	app.mu.RLock()
	var savedName string
	if config := app.configs[device.UDID]; config != nil {
		savedName = config.Name
	}
	app.mu.RUnlock()
	device.applyNameFallback(savedName)
	if device.DeviceType == "" {
		device.DeviceType = "iPhone"
	}
	if device.Connection == "" {
		device.Connection = "unknown"
	}
	return nameRead
}
func (app *application) RefreshDevicesStatus() {
	app.refreshPresence()
	app.refreshDetails()
}
