package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/connector"
	"iosbackup/internal/i18n"
)

var errDeviceDisconnected = errors.New("device Wi-Fi connection remained unavailable; operation cancelled")

type activeDeviceCommand struct {
	connection     string
	cancel         context.CancelCauseFunc
	cancelled      bool
	lastTransferAt time.Time
}

const (
	presencePollInterval = 4 * time.Second  // 设备在线/连接类型轮询（便宜）
	detailPollInterval   = 30 * time.Second // 电量/名称等明细刷新（较贵，低频）
	ssePingInterval      = 20 * time.Second // SSE 心跳，保活长连接
)

// ---- eventHub：SSE 广播总线（非阻塞，慢客户端丢帧） ----

type eventHub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func newEventHub() *eventHub {
	return &eventHub{clients: make(map[chan []byte]struct{})}
}

func (h *eventHub) Subscribe() chan []byte {
	ch := make(chan []byte, 8)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *eventHub) Unsubscribe(ch chan []byte) {
	h.mu.Lock()
	if _, ok := h.clients[ch]; ok {
		delete(h.clients, ch)
		close(ch)
	}
	h.mu.Unlock()
}

// Broadcast 向所有客户端发送；慢客户端丢弃最旧帧，保留最新状态且不阻塞。
func (h *eventHub) Broadcast(payload []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- payload:
		default:
			// 发布者由 h.mu 串行化；接收者只会腾出空间。
			select {
			case <-ch:
			default:
			}
			ch <- payload
		}
	}
}

func (h *eventHub) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// ---- 状态快照 ----

type deviceStatusDTO struct {
	ActiveOperation           string                   `json:"active_operation"`
	BackupCheck               *backupCheckResult       `json:"backup_check,omitempty"`
	BackupCheckActive         bool                     `json:"backup_check_active"`
	RequestedMode             string                   `json:"requested_mode,omitempty"`
	ObservedMode              string                   `json:"observed_mode,omitempty"`
	BackupJobActive           bool                     `json:"backup_job_active"`
	BackupStorageMode         string                   `json:"backup_storage_mode,omitempty"`
	BackupIndex               *backupIndexBrief        `json:"backup_index,omitempty"`
	PresenceKnown             bool                     `json:"presence_known"`
	LastSeen                  string                   `json:"last_seen,omitempty"`
	OperationsAvailable       bool                     `json:"operations_available"`
	UDID                      string                   `json:"udid"`
	Name                      string                   `json:"name"`
	DeviceType                string                   `json:"device_type"`
	Conn                      string                   `json:"conn"` // usb | wifi | offline
	Online                    bool                     `json:"online"`
	Battery                   int                      `json:"battery"`
	Charging                  bool                     `json:"charging"`
	LastBackupAt              string                   `json:"last_backup_at,omitempty"`
	LastBackup                string                   `json:"last_backup"` // 北京时间 "2006-01-02 15:04" 或空
	BackingUp                 bool                     `json:"backing_up"`
	PairingState              string                   `json:"pairing_state"`
	PairingErrorCode          string                   `json:"pairing_error_code"`
	PairingError              string                   `json:"pairing_error"`
	BackupState               string                   `json:"backup_state"`
	BackupJobID               string                   `json:"backup_job_id"`
	AutoBackupHold            bool                     `json:"auto_backup_hold"`
	AutoBackupHoldVersion     string                   `json:"auto_backup_hold_version"`
	AutoBackupHoldPersistence string                   `json:"auto_backup_hold_persistence"`
	LastBackupErrorCode       string                   `json:"last_backup_error_code"`
	LastBackupError           string                   `json:"last_backup_error"`
	LastBackupMessageCode     string                   `json:"last_backup_message_code,omitempty"`
	LastBackupMessageParams   map[string]any           `json:"last_backup_message_params,omitempty"`
	StaleAlertDays            int                      `json:"stale_alert_days,omitempty"`
	BackupProgress            *backupProgressDTO       `json:"backup_progress,omitempty"`
	SealingOperation          *historySealingOperation `json:"sealing_operation,omitempty"`
}

type backupProgressDTO struct {
	ReceiveRate        int64                `json:"receive_bytes_per_second,omitempty"`
	Local              *backupLocalProgress `json:"local,omitempty"`
	State              string               `json:"state"`
	Phase              string               `json:"phase"`
	OverallPercent     *float64             `json:"overall_percent,omitempty"`
	CurrentFilePercent *float64             `json:"current_file_percent,omitempty"`
	CurrentBytes       *int64               `json:"current_bytes,omitempty"`
	CurrentTotalBytes  *int64               `json:"current_total_bytes,omitempty"`
	UpdatedAt          string               `json:"updated_at"`
	LastActivityAt     string               `json:"last_activity_at,omitempty"`
}

type statusSnapshot struct {
	BackupJobsRevision uint64                 `json:"backup_jobs_revision"`
	Timezone           string                 `json:"timezone"`
	ConnectionServices []connectionServiceDTO `json:"connection_services"`
	Devices            []deviceStatusDTO      `json:"devices"`
	BackupInProgress   int                    `json:"backup_in_progress"`
	RemovedDeviceCount int                    `json:"removed_device_count"`
	ConnectorSession   *connector.SessionView `json:"connector_session,omitempty"`
	ActiveConnectors   []connectorTunnelView  `json:"active_connectors,omitempty"`
	Version            string                 `json:"version"` // 构建版本；前端比对以检测「已部署新版本」（SSE 重连即拿到新版本）
}

// activeOperationUnsafe 只解释现有占用，不替代任何准入/互斥判断；调用方持有 app.mu。
func (app *application) activeOperationUnsafe(udid string) string {
	if !app.backupInProgress[udid] {
		return ""
	}
	if job := app.backupJobs[udid]; job != nil && !job.finished {
		return "backup"
	}
	if app.backupChecks[udid] != nil || app.historyReviewInProgress[udid] {
		return "check"
	}
	return "local"
}

// connCode maps internal connection identifiers to public status codes.
func connCode(d *device) string {
	if d.PresenceUnknown {
		return "unknown"
	}
	if !d.IsOnline {
		return "offline"
	}
	if d.Connection == connectionTypeDesc(connectTypeUSB) {
		return "usb"
	}
	return "wifi"
}

func lastBackupStr(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return toBeijingTime(t).Format("2006-01-02 15:04")
}

// buildStatusSnapshot 在读锁下生成当前快照（排序与 handleHome 一致）。
func (app *application) buildStatusSnapshot() statusSnapshot {
	connectorSession := app.connectorStatusSnapshot()
	activeTunnel := app.activeConnectorTunnelSnapshot()
	sealingSnapshots := app.allSealingOperationSnapshots()
	slaAlertDays := app.slaStore.AllStaleAlertDays()
	app.mu.RLock()
	defer app.mu.RUnlock()
	devs := make([]deviceStatusDTO, 0, len(app.devices))
	removedDeviceCount := 0
	for _, config := range app.configs {
		if config != nil && config.RemovedAt != nil {
			removedDeviceCount++
		}
	}
	for udid, d := range app.devices {
		if app.isDeviceRemovedUnsafe(udid) || app.deviceRemovalPending[udid] {
			continue
		}
		operationState := app.deviceOperationStates[udid]
		if operationState.PairingState == "" {
			operationState.PairingState = pairingStateUnknown
		}
		if operationState.BackupState == "" {
			operationState.BackupState = backupStateIdle
			if !d.LastBackup.IsZero() {
				operationState.BackupState = backupStateSucceeded
			}
		}
		var progressDTO *backupProgressDTO
		if progress, ok := app.backupProgress[udid]; ok {
			updatedAt := ""
			if !progress.UpdatedAt.IsZero() {
				updatedAt = app.inDeploymentTime(progress.UpdatedAt).Format(time.RFC3339)
			}
			lastActivityAt := ""
			if !progress.LastActivityAt.IsZero() {
				lastActivityAt = app.inDeploymentTime(progress.LastActivityAt).Format(time.RFC3339)
			}
			now := app.nowTime()
			progressDTO = &backupProgressDTO{
				ReceiveRate:        snapshotReceiveRate(progress, now, operationState.BackupState),
				Local:              snapshotLocalProgress(progress.Local, now, operationState.BackupState),
				LastActivityAt:     lastActivityAt,
				State:              string(progress.State),
				Phase:              progress.Phase,
				OverallPercent:     cloneOptionalFloat64(progress.OverallPercent),
				CurrentFilePercent: cloneOptionalFloat64(progress.CurrentFilePercent),
				CurrentBytes:       cloneOptionalInt64(progress.CurrentBytes),
				CurrentTotalBytes:  cloneOptionalInt64(progress.CurrentTotalBytes),
				UpdatedAt:          updatedAt,
			}
		}
		var indexStatus *backupIndexBrief
		if brief, ok := app.backupIndexStatuses[udid]; ok {
			copy := brief
			indexStatus = &copy
		}
		lastSeen := ""
		if !d.LastSeen.IsZero() {
			lastSeen = app.inDeploymentTime(d.LastSeen).Format(time.RFC3339)
		}
		jobID, requestedMode, observedMode, storageMode := "", "", "", ""
		jobActive := false
		hold := app.backupHoldUnsafe(udid)
		if job := app.backupJobs[udid]; job != nil {
			jobID, requestedMode, observedMode = job.id, job.request.Mode, job.observedMode
			storageMode = job.storageMode()
			if observedMode == "" {
				observedMode = "unknown"
			}
			jobActive = !job.finished
		}
		var sealingOp *historySealingOperation
		if op, ok := sealingSnapshots[udid]; ok {
			copyOp := op
			// 与 /api/backup-history/{udid} 使用完全一致的 busy/removed 权限口径，确保 SSE 实时反映解忙后的按钮恢复。
			busy := app.backupInProgress[udid] || app.sealingInProgress[udid] || app.checkInProgress[udid]
			removed := app.isDeviceRemovedUnsafe(udid)
			copyOp.CanPause = copyOp.CanPause && !removed
			copyOp.CanRetry = copyOp.CanRetry && !busy && !removed
			copyOp.CanDiscard = copyOp.CanDiscard && !busy && !removed
			sealingOp = &copyOp
		}
		devs = append(devs, deviceStatusDTO{
			ActiveOperation: app.activeOperationUnsafe(udid),
			BackupCheck:     app.backupCheckSnapshotUnsafe(udid), BackupCheckActive: app.backupChecks[udid] != nil,
			BackupIndex: indexStatus, RequestedMode: requestedMode, ObservedMode: observedMode, BackupJobActive: jobActive,
			BackupJobID:               jobID,
			BackupStorageMode:         storageMode,
			AutoBackupHold:            hold.Held,
			AutoBackupHoldVersion:     hold.Version,
			AutoBackupHoldPersistence: hold.Persistence,
			PresenceKnown:             !d.PresenceUnknown, LastSeen: lastSeen, OperationsAvailable: d.IsOnline && app.connectionAdmissionUnsafe(d) == nil,
			UDID:                    udid,
			Name:                    d.Name,
			DeviceType:              d.DeviceType,
			Conn:                    connCode(d),
			Online:                  d.IsOnline,
			Battery:                 d.BatteryLevel,
			Charging:                d.IsCharging,
			LastBackup:              lastBackupStr(d.LastBackup),
			LastBackupAt:            app.formatTimestamp(d.LastBackup),
			StaleAlertDays:          slaAlertDays[udid],
			BackingUp:               app.backupInProgress[udid],
			PairingState:            operationState.PairingState,
			PairingErrorCode:        operationState.PairingErrorCode,
			PairingError:            operationState.PairingError,
			BackupState:             operationState.BackupState,
			LastBackupErrorCode:     operationState.BackupErrorCode,
			LastBackupError:         operationState.LastBackupError,
			LastBackupMessageCode:   operationState.LastBackupMessageCode,
			LastBackupMessageParams: cloneBackupMessageParams(operationState.LastBackupMessageParams),
			BackupProgress:          progressDTO,
			SealingOperation:        sealingOp,
		})
	}
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].Online != devs[j].Online {
			return devs[i].Online
		}
		if devs[i].Name == devs[j].Name {
			return devs[i].UDID < devs[j].UDID
		}
		return devs[i].Name < devs[j].Name
	})
	jobsRevision := uint64(0)
	if app.backupJobRecords != nil {
		jobsRevision = app.backupJobRecords.revisionNumber()
	}
	return statusSnapshot{
		BackupJobsRevision: jobsRevision,
		Timezone:           app.deploymentLocation().String(),
		ConnectionServices: app.connectionServicesUnsafe(),
		Devices:            devs,
		BackupInProgress:   len(app.backupInProgress),
		RemovedDeviceCount: removedDeviceCount,
		ConnectorSession:   connectorSession,
		ActiveConnectors:   app.decorateActiveConnectorsUnsafe(activeTunnel),
		Version:            buildinfo.Version,
	}
}

// broadcastStatus 仅在快照相对上次发生变化时广播（事件化，不刷屏）。
func (app *application) broadcastStatus() {
	app.statusPublishMu.Lock()
	defer app.statusPublishMu.Unlock()
	if app.hub == nil {
		return
	}
	snapshot := app.buildStatusSnapshot()
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	for i := range snapshot.ConnectionServices {
		snapshot.ConnectionServices[i].LastSuccess = ""
	}
	for i := range snapshot.Devices {
		snapshot.Devices[i].LastSeen = ""
	}
	comparison, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	app.mu.Lock()
	changed := string(comparison) != app.lastSnapshotJSON
	if changed {
		app.lastSnapshotJSON = string(comparison)
	}
	app.mu.Unlock()
	if changed {
		app.hub.Broadcast(payload)
	}
}

// ---- 中央状态轮询 ----

// statusPoller 后端集中轮询设备状态，变化时经 SSE 广播。
// presence（在线/连接类型）每 presencePollInterval 刷新；明细（电量/名称）低频刷新。
func (app *application) statusPoller(ctx context.Context) {
	// 一个明细 worker；队列容量为一，慢设备不会阻塞健康扫描或积累 goroutine。
	details := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-details:
				app.mu.RLock()
				pending := app.connectionRefreshPending
				app.mu.RUnlock()
				if pending {
					app.refreshRecoveredConnections()
				} else {
					app.refreshDetails()
				}
				app.broadcastStatus()
			}
		}
	}()
	defer func() { <-done }()
	scheduleDetails := func() {
		select {
		case details <- struct{}{}:
		default:
		}
	}
	if _, localUSBCandidates, localUSBRetries := app.refreshPresenceForPoller(); len(localUSBCandidates) > 0 || len(localUSBRetries) > 0 {
		if len(localUSBCandidates) > 0 {
			app.scheduleLocalUSBPairing(localUSBCandidates)
		}
		if len(localUSBRetries) > 0 {
			app.scheduleLocalUSBValidation(localUSBRetries)
		}
	}
	scheduleDetails()
	app.broadcastStatus()
	interval := app.runtimeConfig.PresenceInterval
	if interval <= 0 {
		interval = presencePollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastDetail := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			newOnline, localUSBCandidates, localUSBRetries := app.refreshPresenceForPoller()
			if len(localUSBCandidates) > 0 {
				app.scheduleLocalUSBPairing(localUSBCandidates)
			}
			if len(localUSBRetries) > 0 {
				app.scheduleLocalUSBValidation(localUSBRetries)
			}
			app.mu.RLock()
			pending := app.connectionRefreshPending
			app.mu.RUnlock()
			if app.remoteBridgeEnabled() {
				app.requestConnectorPairRecords()
			}
			if newOnline || pending || time.Since(lastDetail) >= detailPollInterval {
				scheduleDetails()
				lastDetail = time.Now()
			}
			app.broadcastStatus()
		}
	}

}

// refreshPresence 轻量刷新在线状态与连接类型（不跑 getDeviceInfo）。
// 返回是否有设备「新上线」（用于触发一次明细刷新）。
func (app *application) refreshPresence() bool {
	newOnline, _, _ := app.refreshPresenceForPoller()
	return newOnline
}

// refreshPresenceForPoller 刷新在线状态，并返回：
//   - localUSBCandidates：新上线（含从离线或 Wi-Fi 切换至本地 USB）或尚未完成首次校验（空/unknown）的本地 USB 设备，允许单飞 pair；
//   - localUSBRetries：处于瞬时失败且退避到期的本地 USB 设备，仅允许单飞 validate（不调用 pair）。
func (app *application) refreshPresenceForPoller() (bool, []string, []string) {
	app.mu.RLock()
	beforeOnline := make(map[string]bool, len(app.devices))
	beforeLocalUSB := make(map[string]bool, len(app.devices))
	for udid, d := range app.devices {
		beforeOnline[udid] = d.IsOnline
		beforeLocalUSB[udid] = d.IsOnline && !d.PresenceUnknown && isLocalUSBDevice(d)
	}
	app.mu.RUnlock()
	app.scanConnections(app.rootCtx)
	now := app.nowTime()
	app.mu.RLock()
	defer app.mu.RUnlock()
	newOnline := false
	var localUSBCandidates []string
	var localUSBRetries []string
	for udid, d := range app.devices {
		if d.IsOnline && !beforeOnline[udid] {
			newOnline = true
		}
		if d.IsOnline && !d.PresenceUnknown && isLocalUSBDevice(d) {
			st := app.deviceOperationStates[udid]
			if !beforeLocalUSB[udid] || st.PairingState == "" || st.PairingState == pairingStateUnknown {
				localUSBCandidates = append(localUSBCandidates, udid)
			} else if st.PairingState == pairingStateFailed && isTransientLocalUSBPairingError(st.PairingErrorCode) {
				if retry, ok := app.usbPairingRetry[udid]; ok && !retry.nextAttempt.IsZero() && !now.Before(retry.nextAttempt) {
					localUSBRetries = append(localUSBRetries, udid)
				}
			}
		}
	}
	return newOnline, localUSBCandidates, localUSBRetries
}

// registerActiveDeviceCommand 登记可由在线状态监控取消的长设备命令。
// release 只移除本次登记，避免旧命令退出时误删同 UDID 的新命令。
func (app *application) registerActiveDeviceCommand(udid, connection string, cancel context.CancelCauseFunc) func() {
	command := &activeDeviceCommand{connection: connection, cancel: cancel}
	app.mu.Lock()
	app.activeDeviceCommands[udid] = command
	delete(app.deviceOfflineSince, udid)
	app.mu.Unlock()
	return func() {
		app.mu.Lock()
		if app.activeDeviceCommands[udid] == command {
			delete(app.activeDeviceCommands, udid)
			delete(app.deviceOfflineSince, udid)
		}
		app.mu.Unlock()
	}
}

// applyPresenceSnapshot 发布一次轻量设备快照，并在网络长命令连续离线超过宽限期后取消它。
// cancel 在锁外执行；单次扫描缺失不会误杀正常的 mDNS/netmuxd 抖动。
func (app *application) applyPresenceSnapshot(online map[string]*device, now time.Time) (newOnline, configCreated bool) {
	networkOnline := make(map[string]*device)
	for udid, device := range online {
		if connTypeFromDesc(device.Connection) == connectTypeNetwork {
			networkOnline[udid] = device
		}
	}
	return app.applyPresenceSnapshotWithNetwork(online, networkOnline, now)
}

// applyPresenceSnapshotWithNetwork 同时接收原始 netmuxd 列表。合并后的设备列表会按 USB
// 优先覆盖同 UDID 的 Wi-Fi 记录，但正在运行的 Wi-Fi 命令仍必须以 netmuxd 是否看见设备
// 为准，不能因为用户中途插入 USB 就把健康的 Wi-Fi 任务误判为离线。
func (app *application) applyPresenceSnapshotWithNetwork(online, networkOnline map[string]*device, now time.Time) (newOnline, configCreated bool) {
	return app.applyPresenceSnapshotValid(online, networkOnline, now, [3]bool{true, true, true}, 0)
}

func (app *application) applyPresenceSnapshotValid(online, networkOnline map[string]*device, now time.Time, valid [3]bool, revision uint64) (newOnline, configCreated bool) {
	grace := app.runtimeConfig.DeviceDisconnectGrace
	if grace <= 0 {
		grace = defaultRuntimeConfig().DeviceDisconnectGrace
	}
	type pendingCancel struct {
		udid   string
		cancel context.CancelCauseFunc
	}
	type pendingPresenceNotification struct {
		udid   string
		name   string
		online bool
	}
	var pending []pendingCancel
	var presenceNotifications []pendingPresenceNotification

	app.mu.Lock()
	if revision != 0 && revision != app.connectionRevision {
		app.mu.Unlock()
		return
	}
	for udid, od := range online {
		if app.isDeviceRemovedUnsafe(udid) {
			delete(app.devices, udid)
			delete(app.devicePresenceMissingSince, udid)
			delete(app.usbPairingCheckedGen, udid)
			delete(app.usbPairingRetry, udid)
			continue
		}
		if app.deviceRemovalPending[udid] {
			continue
		}
		if d, ok := app.devices[udid]; ok {
			wasLocalUSB := d.IsOnline && isLocalUSBDevice(d)
			if !d.IsOnline {
				newOnline = true
				presenceNotifications = append(presenceNotifications, pendingPresenceNotification{udid: udid, name: d.Name, online: true})
			}
			d.IsOnline = true
			d.PresenceUnknown = false
			d.LastSeen = now
			d.Connection = od.Connection
			d.remoteConnection = od.remoteConnection
			if wasLocalUSB && !isLocalUSBDevice(d) {
				delete(app.usbPairingCheckedGen, udid)
				delete(app.usbPairingRetry, udid)
			}
		} else {
			d := &device{UDID: udid, IsOnline: true, Connection: od.Connection, LastSeen: now, remoteConnection: od.remoteConnection}
			var savedName string
			if config := app.configs[udid]; config != nil {
				savedName = config.Name
			}
			d.applyNameFallback(savedName)
			app.devices[udid] = d
			newOnline = true
			presenceNotifications = append(presenceNotifications, pendingPresenceNotification{udid: udid, name: d.Name, online: true})
		}
		delete(app.devicePresenceMissingSince, udid)
		// 发现即建默认配置，保证「立即备份」可用（首页提速后不再在请求路径上建配置）
		if app.ensureConfigUnsafe(udid, app.devices[udid].knownName()) {
			configCreated = true
		}
	}
	for udid, d := range app.devices {
		if app.isDeviceRemovedUnsafe(udid) {
			delete(app.devices, udid)
			delete(app.deviceOfflineSince, udid)
			delete(app.devicePresenceMissingSince, udid)
			continue
		}
		_, listed := online[udid]
		backend := connectionUSB
		if isNetworkConnection(d.Connection) {
			backend = connectionWiFi
		} else if d.remoteConnection {
			backend = connectionRemote
		}
		known := listed || valid[backend]
		d.PresenceUnknown = !known
		if !known {
			delete(app.devicePresenceMissingSince, udid)
		}
		if known && !listed && d.IsOnline {
			if connTypeFromDesc(d.Connection) != connectTypeNetwork {
				d.IsOnline = false
				delete(app.usbPairingCheckedGen, udid)
				delete(app.usbPairingRetry, udid)
				presenceNotifications = append(presenceNotifications, pendingPresenceNotification{udid: udid, name: d.Name, online: false})
				delete(app.devicePresenceMissingSince, udid)
			} else if since, tracked := app.devicePresenceMissingSince[udid]; !tracked {
				// iOS 休眠或 mDNS/netmuxd 刷新会造成短时发现空窗。Wi-Fi 设备先保持
				// 上一帧状态；只有连续缺失达到宽限期后才对页面发布离线。
				app.devicePresenceMissingSince[udid] = now
			} else if now.Sub(since) >= grace {
				d.IsOnline = false
				presenceNotifications = append(presenceNotifications, pendingPresenceNotification{udid: udid, name: d.Name, online: false})
				delete(app.devicePresenceMissingSince, udid)
			}
		}
		command := app.activeDeviceCommands[udid]
		commandOnline := listed
		commandKnown := known
		if command != nil && command.connection == connectTypeNetwork {
			// 运行中的命令固定在 netmuxd socket；合并视图即使显示 USB，也不能替代网络在线证据。
			_, commandOnline = networkOnline[udid]
			commandKnown = valid[connectionWiFi]
		}
		if !commandKnown {
			delete(app.deviceOfflineSince, udid)
			continue
		}
		if commandOnline {
			app.setBackupProgressConnectionUnsafe(udid, true, now)
			delete(app.deviceOfflineSince, udid)
			continue
		}
		if command == nil || command.connection != connectTypeNetwork || command.cancelled {
			delete(app.deviceOfflineSince, udid)
			continue
		}
		since, tracked := app.deviceOfflineSince[udid]
		if !tracked {
			app.deviceOfflineSince[udid] = now
			if command.lastTransferAt.IsZero() || now.Sub(command.lastTransferAt) > backupReceiveRateQuietWindow {
				app.setBackupProgressConnectionUnsafe(udid, false, now)
			}
			continue
		}
		if now.Sub(since) >= grace {
			command.cancelled = true
			pending = append(pending, pendingCancel{udid: udid, cancel: command.cancel})
		} else if command.lastTransferAt.IsZero() || now.Sub(command.lastTransferAt) > backupReceiveRateQuietWindow {
			app.setBackupProgressConnectionUnsafe(udid, false, now)
		}
	}
	app.mu.Unlock()

	for _, item := range pending {
		app.addWarnLog(item.udid, fmt.Sprintf("event=device.disconnected Cancelling long operation after Wi-Fi unavailable for %s", grace))
		item.cancel(errDeviceDisconnected)
	}
	if manager := app.notificationManagerSnapshot(); manager != nil {
		for _, item := range presenceNotifications {
			if item.online {
				manager.SendDeviceOnline(item.name, item.udid)
			} else {
				manager.SendDeviceOffline(item.name, item.udid)
			}
		}
	}
	return newOnline, configCreated
}

// refreshDetails 在副本上跑 getDeviceInfo（无锁、慢），再回写（短锁），避免长时间持锁与数据竞争。
func (app *application) refreshDetails() {
	if !app.detailRefreshMu.TryLock() {
		return
	}
	defer app.detailRefreshMu.Unlock()
	release, err := app.beginConnectionTask(nil)
	if err != nil {
		return
	}
	defer release()
	app.mu.RLock()
	copies := make([]device, 0, len(app.devices))
	epochs := make(map[string]uint64)
	for _, d := range app.devices {
		if !d.IsOnline || d.PresenceUnknown {
			continue
		}
		state := app.deviceOperationStates[d.UDID].PairingState
		if isLocalUSBDevice(d) && state != pairingStatePaired {
			// 本地 USB 设备未确认 paired 前跳过需要 lockdownd 握手的 ideviceinfo，
			// 杜绝未配对或锁屏设备每 30 秒触发隐式配对/信任弹窗风暴；Wi-Fi/远端设备不设此门禁。
			continue
		}
		copies = append(copies, *d)
		epochs[d.UDID] = app.connectionEpochUnsafe(d)
	}
	app.mu.RUnlock()
	for i := range copies {
		if app.rootCtx.Err() != nil {
			return
		}
		app.getDeviceInfoInTask(&copies[i])
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	for _, copy := range copies {
		if d := app.devices[copy.UDID]; d != nil && d.IsOnline && !d.PresenceUnknown && d.Connection == copy.Connection && d.remoteConnection == copy.remoteConnection && app.connectionEpochUnsafe(d) == epochs[d.UDID] {
			d.Name, d.DeviceType, d.BatteryLevel, d.IsCharging = copy.Name, copy.DeviceType, copy.BatteryLevel, copy.IsCharging
			d.nameIsFallback = copy.nameIsFallback
		}
	}
}

// ---- SSE 端点 ----

func (app *application) handleEvents(w http.ResponseWriter, r *http.Request) {
	var rootDone <-chan struct{}
	if app.rootCtx != nil {
		rootDone = app.rootCtx.Done()
		if app.rootCtx.Err() != nil {
			return
		}
	}
	ip := requestIP(r)
	if app.sseLimiter == nil || !app.sseLimiter.Acquire(ip) {
		writeError(w, http.StatusServiceUnavailable, i18n.SSECapacity)
		return
	}
	defer app.sseLimiter.Release(ip)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, i18n.OperationFailed)
		return
	}
	if app.rootCtx != nil {
		controller := http.NewResponseController(w)
		deadlineDone := make(chan struct{})
		stopDeadline := context.AfterFunc(app.rootCtx, func() {
			defer close(deadlineDone)
			_ = controller.SetWriteDeadline(time.Now())
		})
		defer func() {
			if !stopDeadline() {
				<-deadlineDone
			}
			_ = controller.SetWriteDeadline(time.Time{})
		}()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // 关反代缓冲

	// 订阅和首帧取样不能与发布交错，否则旧帧可能排在新首帧之后。
	app.statusPublishMu.Lock()
	ch := app.hub.Subscribe()
	payload, err := json.Marshal(app.buildStatusSnapshot())
	app.statusPublishMu.Unlock()
	defer app.hub.Unsubscribe(ch)

	// 网络写入在锁外，慢连接不阻塞发布或其他连接。
	if err == nil {
		if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", payload); writeErr != nil {
			return
		}
		flusher.Flush()
	}

	ping := time.NewTicker(ssePingInterval)
	defer ping.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-rootDone:
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", msg); writeErr != nil {
				return
			}
			flusher.Flush()
		case <-ping.C:
			if _, writeErr := fmt.Fprint(w, ": ping\n\n"); writeErr != nil {
				return
			}
			flusher.Flush()
		}
	}
}
