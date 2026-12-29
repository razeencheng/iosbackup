package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"iosbackup/internal/i18n"
)

var errBackupStoppedByUser = errors.New("backup stopped by user")

// backupJob 的可变字段由 app.mu 保护；一次登记同时占用设备、连接与并发容量。
type backupJob struct {
	historyPolicyOnly                 bool
	historyCleanup                    string
	historyState                      string
	resumeHoldVersion                 string
	backupRoot                        string
	request                           backupRequest
	observedMode                      string
	startedAt                         time.Time
	id, udid                          string
	automatic                         bool
	source                            string
	connEpoch                         uint64
	connEpochSet                      bool
	ctx                               context.Context
	cancel                            context.CancelCauseFunc
	device                            *device
	config                            *backupConfig
	release                           func()
	workerDone                        func()
	result                            error
	failureDiag                       *backupFailureDiagnostic
	resultSet, finished, stopAccepted bool
	commandFinished                   bool
}

func (job *backupJob) triggerSource() string {
	if job == nil {
		return "manual"
	}
	if job.source != "" {
		return job.source
	}
	if job.automatic {
		return "automatic"
	}
	return "manual"
}

// 停止风险取自任务接收时的配置快照，不读取随后编辑的设备设置。
// 历史模式准备失败会直接结束任务，不会退回原地覆盖。
func (job *backupJob) storageMode() string {
	if job.config == nil {
		return ""
	}
	if job.config.History.Enabled {
		return "history"
	}
	return "in_place"
}

type backupJobOptions struct {
	ctx                 context.Context
	automatic           bool
	source              string
	resumeHold          bool
	checkBusyProbe      bool
	checkBatteryGate    bool
	checkSchedule       bool
	remoteConnectionSet bool
	remoteConnection    bool
	request             backupRequest
}

func (app *application) beginBackupJob(udid, connection, sessionID string, automatic bool, requests ...backupRequest) (*backupJob, error) {
	request := backupRequest{Mode: "auto"}
	if len(requests) > 0 {
		request = requests[0]
	}
	opts := backupJobOptions{
		automatic:      automatic,
		source:         "manual",
		resumeHold:     !automatic,
		checkBusyProbe: !automatic,
		request:        request,
	}
	if automatic {
		opts.source = "automatic"
	}
	return app.beginBackupJobWithOptions(udid, connection, sessionID, opts)
}

// beginShortcutBackupJob 以独立来源“shortcut”登记备份任务。
// 与控制台手动触发不同，它不会解除管理员暂停的自动备份计划，并排斥正在进行的调度检查。
func (app *application) beginShortcutBackupJob(udid string, request backupRequest) (*backupJob, error) {
	return app.beginShortcutBackupJobWithContext(nil, udid, request)
}

func (app *application) beginShortcutBackupJobWithContext(ctx context.Context, udid string, request backupRequest) (*backupJob, error) {
	return app.beginBackupJobWithOptions(udid, "", "", backupJobOptions{
		ctx:              ctx,
		automatic:        false,
		source:           "shortcut",
		resumeHold:       false,
		checkBusyProbe:   true,
		checkBatteryGate: true,
		request:          request,
	})
}

func (app *application) beginBackupJobWithOptions(udid, connection, sessionID string, opts backupJobOptions) (*backupJob, error) {
	request, err := opts.request.normalized()
	if err != nil {
		return nil, err
	}
	automatic := opts.automatic
	source := opts.source
	if source == "" {
		source = "manual"
		if automatic {
			source = "automatic"
		}
	}
	app.mu.Lock()
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.Unlock()
		return nil, err
	}
	d := cloneDevice(app.devices[udid])
	if d == nil {
		app.finishBackupStateUnsafe(udid, errDeviceNotFound)
		app.mu.Unlock()
		app.broadcastStatus()
		return nil, errDeviceNotFound
	}
	app.mu.Unlock()
	if connection != "" {
		d.Connection = connection
		if opts.remoteConnectionSet {
			d.remoteConnection = opts.remoteConnection && !isNetworkConnection(connection)
		} else if isNetworkConnection(connection) {
			d.remoteConnection = false
		}
	}
	if !app.backupSem.tryAcquire() {
		return nil, i18n.NewError(i18n.BackupBusy, nil)
	}
	releaseConnection, err := app.beginConnectionTask(d)
	if err != nil {
		app.backupSem.release()
		return nil, err
	}
	release := func() { releaseConnection(); app.backupSem.release() }
	accepted := false
	defer func() {
		if !accepted {
			release()
		}
	}()
	app.mu.Lock()
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.Unlock()
		return nil, err
	}
	if app.backupInProgress[udid] || app.sealingInProgress[udid] || (opts.checkBusyProbe && app.checkInProgress[udid]) {
		app.mu.Unlock()
		return nil, errDeviceBusy
	}
	if err := app.connectionAdmissionUnsafe(d); err != nil {
		app.mu.Unlock()
		return nil, err
	}
	cfg := cloneBackupConfig(app.configs[udid])
	if cfg == nil {
		app.mu.Unlock()
		return nil, i18n.NewError(i18n.ConfigInvalid, nil)
	}
	if automatic && !cfg.AutoBackupEnabled {
		app.mu.Unlock()
		return nil, i18n.NewError(i18n.Busy, nil)
	}
	if automatic && app.backupHoldUnsafe(udid).Held {
		app.mu.Unlock()
		return nil, i18n.NewError(i18n.BackupAutoHeld, nil)
	}
	connEpoch := app.connectionEpochUnsafe(d)
	wasOnline := d.IsOnline
	// 先在 app.mu 内预占设备，再释放锁做 Store 扫描，避免 TOCTOU 并遵守锁顺序。
	app.backupInProgress[udid] = true
	app.mu.Unlock()
	reacquired := false
	defer func() {
		if !accepted && !reacquired {
			app.mu.Lock()
			delete(app.backupInProgress, udid)
			app.mu.Unlock()
			app.warmController().wakeIfPending()
		}
	}()

	// 不在登记 backupJob 前同步阻塞等待在途预热 AbortWork，避免 HTTP 启动请求无法返回任务 ID 或阻断 mux 恢复；
	// backupInProgress[udid] 已阻断新预热启动，runBackupJob 启动后立即在可停止的 job.ctx 下抢占在途预热。
	admitCtx := opts.ctx
	if admitCtx == nil {
		admitCtx = app.rootCtx
	}
	if admitCtx == nil {
		admitCtx = context.Background()
	}
	if err := app.checkDeviceSealingAdmissionNonBlocking(admitCtx, udid, true, !cfg.History.Enabled); err != nil {
		return nil, err
	}

	app.mu.Lock()
	reacquired = true
	defer func() {
		if !accepted {
			delete(app.backupInProgress, udid)
		}
		app.mu.Unlock()
		if !accepted {
			app.warmController().wakeIfPending()
		}
	}()
	if app.connectionClosed || (app.rootCtx != nil && app.rootCtx.Err() != nil) {
		return nil, errConnectionUnavailable
	}
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		return nil, err
	}
	latestDev := cloneDevice(app.devices[udid])
	if latestDev == nil {
		return nil, errDeviceNotFound
	}
	if wasOnline && !latestDev.IsOnline {
		return nil, i18n.NewError(i18n.Offline, nil)
	}
	if connection != "" {
		latestDev.Connection = connection
		if opts.remoteConnectionSet {
			latestDev.remoteConnection = opts.remoteConnection && !isNetworkConnection(connection)
		} else if isNetworkConnection(connection) {
			latestDev.remoteConnection = false
		}
	}
	if err := app.connectionAdmissionUnsafe(latestDev); err != nil {
		return nil, err
	}
	if app.connectionEpochUnsafe(latestDev) != connEpoch {
		return nil, errConnectionUnavailable
	}
	cfg = cloneBackupConfig(app.configs[udid])
	if cfg == nil {
		return nil, i18n.NewError(i18n.ConfigInvalid, nil)
	}
	if automatic {
		if !cfg.AutoBackupEnabled {
			return nil, i18n.NewError(i18n.Busy, nil)
		}
		if app.backupHoldUnsafe(udid).Held {
			return nil, i18n.NewError(i18n.BackupAutoHeld, nil)
		}
		if opts.checkSchedule {
			now := app.nowTime()
			if !inBackupWindow(now, cfg.StartTime, cfg.EndTime) {
				return nil, i18n.NewError(i18n.Busy, nil)
			}
			lastBackupTime := cfg.LastBackup
			if lastBackupTime.IsZero() {
				lastBackupTime = latestDev.LastBackup
			}
			if now.Sub(lastBackupTime) < time.Duration(cfg.BackupInterval)*time.Hour {
				return nil, i18n.NewError(i18n.Busy, nil)
			}
			if latestDev.BatteryLevel > 0 && latestDev.BatteryLevel < cfg.MinBatteryLevel {
				return nil, i18n.NewError(i18n.LowBattery, map[string]any{"battery": latestDev.BatteryLevel, "min_battery": cfg.MinBatteryLevel})
			}
			if cfg.OnlyWhenCharging && !latestDev.IsCharging {
				return nil, i18n.NewError(i18n.NotCharging, nil)
			}
		}
	} else if opts.checkBatteryGate {
		if cfg.OnlyWhenCharging && !latestDev.IsCharging {
			return nil, i18n.NewError(i18n.NotCharging, nil)
		}
		if latestDev.BatteryLevel < cfg.MinBatteryLevel {
			return nil, i18n.NewError(i18n.LowBattery, map[string]any{"battery": latestDev.BatteryLevel, "min_battery": cfg.MinBatteryLevel})
		}
	}
	d = latestDev
	if sessionID == "" {
		sessionID = newBackupSessionID()
	}
	ctx, cancel := context.WithCancelCause(app.rootCtx)
	// 在持 app.mu 且确认未关停后立即登记到 sealingWorkers，并在 finishBackupJob 写入终态记录后才 Done，
	// 防止关停先完成 backupJobRecords.close 而遗漏本次任务终态。
	app.sealingWorkers.Add(1)
	var workerDoneOnce sync.Once
	workerDone := func() { workerDoneOnce.Do(app.sealingWorkers.Done) }
	job := &backupJob{request: request, startedAt: app.nowTime(), id: sessionID, udid: udid, automatic: automatic, source: source, connEpoch: connEpoch, connEpochSet: true, ctx: ctx, cancel: cancel, device: d, config: cfg, release: release, workerDone: workerDone}
	if hold := app.backupHoldUnsafe(udid); opts.resumeHold && hold.Held {
		job.resumeHoldVersion = hold.Version
	}
	if app.backupJobs == nil {
		app.backupJobs = make(map[string]*backupJob)
	}
	app.backupJobs[udid] = job
	if app.backupJobRecords != nil {
		app.backupJobRecords.start(&backupJobSeed{ID: job.id, UDID: udid, DeviceName: d.Name, Source: source, RequestedMode: request.Mode, StartedAt: job.startedAt})
	}
	state := app.deviceOperationStates[udid]
	state.BackupState, state.BackupErrorCode, state.LastBackupError = backupStateStarting, "", ""
	state.LastBackupMessageCode, state.LastBackupMessageParams = "", nil
	app.deviceOperationStates[udid] = state
	app.backupProgress[udid] = backupProgress{State: backupProgressPreparing, Phase: "preparing", UpdatedAt: app.nowTime()}
	accepted = true
	return job, nil
}

// recordBackupResult 冻结执行结果，后到的停止不能改写已经确认的成功或故障。
func (app *application) recordBackupResult(job *backupJob, err error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.backupJobs[job.udid] == job && !job.resultSet {
		job.result, job.resultSet = err, true
	}
}

func (app *application) finishBackupJob(job *backupJob, err error) {
	if job.workerDone != nil {
		defer job.workerDone()
	}
	app.recordBackupResult(job, err)
	job.cancel(nil)
	job.release()
	// 先锁住索引收束，再释放设备占用，旧任务不能清理下一次备份的写入租约。
	manager := app.lockBackupIndexFinish()
	finished, success := false, false
	app.mu.Lock()
	if app.backupJobs[job.udid] == job {
		job.finished = true
		finished, success = true, job.result == nil
		app.finishBackupOperationUnsafe(job.udid, job.result, app.nowTime())
	}
	app.mu.Unlock()
	var lease *backupIndexWrite
	if manager != nil {
		if finished {
			lease = manager.releaseWriteUnsafe(job.udid)
		}
		manager.mu.Unlock()
	}
	if finished && app.backupJobRecords != nil {
		state, code := backupStateSucceeded, ""
		if job.result != nil {
			state, code = backupFailureState(job.result)
		}
		app.backupJobRecords.finish(job.id, state, code, app.nowTime())
	}
	app.afterBackupIndexWrite(manager, lease, success)
	app.broadcastStatus()
	if finished {
		// 无论本次备份成功封存，还是在等待授权超时/手动停止后销毁了已认领的热副本，
		// 均在空闲后重新排入预热队列（若已有匹配热副本会自动幂等跳过）。
		app.warmController().schedule(job.udid)
	}
}

func (app *application) finishBackupOperationUnsafe(udid string, err error, at time.Time) {
	app.finishBackupProgressUnsafe(udid, err, at)
	app.finishBackupStateUnsafe(udid, err)
	delete(app.backupInProgress, udid)
}
