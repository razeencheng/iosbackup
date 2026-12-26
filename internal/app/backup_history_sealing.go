package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
)

const (
	sealingStateQueued      = "queued"
	sealingStateRunning     = "running"
	sealingStateStopping    = "stopping"
	sealingStatePaused      = "paused"
	sealingStateFailed      = "failed"
	sealingStateDataSuspect = "data_suspect"
	sealingStateDiscarding  = "discarding"

	sealingGenerationTimeout = 30 * time.Second
	sealingBusyRetryDefault  = 2 * time.Second
)

// historySealingOperation 是向 /api/status、SSE 与 /api/backup-history/{udid} 暴露的纯内存封存快照。
type historySealingOperation struct {
	AttemptID    string `json:"attempt_id,omitempty"`
	StoreID      string `json:"store_id,omitempty"`
	WorkID       string `json:"work_id,omitempty"`
	EpochID      string `json:"epoch_id,omitempty"`
	State        string `json:"state"`
	Phase        string `json:"phase,omitempty"`
	ScannedFiles int64  `json:"scanned_files,omitempty"`
	SyncedFiles  int64  `json:"synced_files,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
	PendingCount int    `json:"pending_count,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	CanPause     bool   `json:"can_pause,omitempty"`
	CanRetry     bool   `json:"can_retry,omitempty"`
	CanDiscard   bool   `json:"can_discard,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
}

type preservedWorkRecord struct {
	UDID              string
	StoreID           string
	WorkID            string
	Point             backupstore.Point
	TransferConfirmed bool
}

type sealingCandidate struct {
	UDID              string
	StoreID           string
	WorkID            string
	EpochID           string
	Point             backupstore.Point
	Preserved         bool
	TransferConfirmed bool
}

type sealingDeviceState struct {
	op               historySealingOperation
	activeCancel     context.CancelFunc
	activeDone       chan struct{}
	foregroundActive bool
	foregroundJobID  string
	pausedWork       map[string]bool
	failedWork       map[string]string
	suspectWork      map[string]bool
}

// sealingCoordinator 仅管理内存中的封存状态与唤醒信号；
// 锁序铁律：持有 c.mu 期间绝不获取 app.mu、backupStorage.mu、configPersistMu 或调用任何 Store.*。
type sealingCoordinator struct {
	mu         sync.Mutex
	devices    map[string]*sealingDeviceState
	wakeCh     chan struct{}
	idlePasses atomic.Int64
}

func newSealingCoordinator() *sealingCoordinator {
	return &sealingCoordinator{
		devices: map[string]*sealingDeviceState{},
		wakeCh:  make(chan struct{}, 1),
	}
}

func (app *application) sealingController() *sealingCoordinator {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.sealing == nil {
		app.sealing = newSealingCoordinator()
	}
	return app.sealing
}

func (c *sealingCoordinator) reset() {
	c.mu.Lock()
	c.devices = map[string]*sealingDeviceState{}
	c.mu.Unlock()
}

func (c *sealingCoordinator) wake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *sealingCoordinator) deviceUnsafe(udid string) *sealingDeviceState {
	st := c.devices[udid]
	if st == nil {
		st = &sealingDeviceState{
			pausedWork:  map[string]bool{},
			failedWork:  map[string]string{},
			suspectWork: map[string]bool{},
		}
		c.devices[udid] = st
	}
	return st
}

func (c *sealingCoordinator) snapshot(udid string) *historySealingOperation {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.devices[udid]
	if st == nil || st.op.State == "" {
		return nil
	}
	cp := st.op
	return &cp
}

func (c *sealingCoordinator) allSnapshots() map[string]historySealingOperation {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.devices) == 0 {
		return nil
	}
	out := make(map[string]historySealingOperation, len(c.devices))
	for udid, st := range c.devices {
		if st != nil && st.op.State != "" {
			out[udid] = st.op
		}
	}
	return out
}

func (c *sealingCoordinator) hasPendingOrActive(udid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.devices[udid]
	return st != nil && st.op.State != ""
}

func (c *sealingCoordinator) isStopping(udid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.devices[udid]
	return st != nil && st.op.State == sealingStateStopping
}

func (c *sealingCoordinator) clearWorkState(udid, attemptID, workID string) {
	c.mu.Lock()
	if cur := c.devices[udid]; cur != nil {
		delete(cur.pausedWork, workID)
		delete(cur.failedWork, workID)
		delete(cur.suspectWork, workID)
		if cur.op.WorkID == workID || (attemptID != "" && cur.op.AttemptID == attemptID) {
			cur.op = historySealingOperation{}
		}
	}
	c.mu.Unlock()
}

func (app *application) sealingOperationSnapshot(udid string) *historySealingOperation {
	return app.sealingController().snapshot(udid)
}

func (app *application) allSealingOperationSnapshots() map[string]historySealingOperation {
	return app.sealingController().allSnapshots()
}

// sealingTransferConfidence 从既有 schema 1 的 Point.Check.Reason 提取传输置信度：
//   - sync_writeback_failed：按方案 B 禁止再重试或发布，只能清理重来；
//   - transfer_confirmed：允许在快检与代际通过后升格 normal 并推进 LastBackup；
//   - 其余（sync_started 硬重启、transfer_unconfirmed、PR 1 commit_pending、以及 v1.6.0/PR 1 旧版 BytesKnown=true）：
//     均允许自动续跑，但最终封顶按 pending 归档，不推进 LastBackup 或污染 normal 增量基线。
func sealingTransferConfidence(point backupstore.Point) (confirmed bool, suspect bool) {
	switch point.Check.Reason {
	case backupstore.SealingReasonSyncWritebackFailed:
		return false, true
	case backupstore.SealingReasonTransferConfirmed:
		return true, false
	default:
		return false, false
	}
}

func (app *application) sealingUpdatedAt() string {
	return app.formatTimestamp(app.nowTime())
}

func (app *application) seedSealingSnapshots(udid string, points []backupstore.Point, preserved []preservedWorkRecord) {
	c := app.sealingController()
	nowText := app.sealingUpdatedAt()
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.deviceUnsafe(udid)
	if st.foregroundActive ||
		(st.op.State == sealingStateRunning && st.activeCancel != nil) ||
		st.op.State == sealingStateStopping ||
		st.op.State == sealingStateDiscarding {
		return
	}
	candidates := mergeSealingCandidates(udid, points, preserved)
	if len(candidates) == 0 {
		st.op = historySealingOperation{}
		return
	}
	first := candidates[0]
	_, suspect := sealingTransferConfidence(first.Point)
	if suspect || st.suspectWork[first.WorkID] {
		st.suspectWork[first.WorkID] = true
		st.op = historySealingOperation{
			StoreID:      first.StoreID,
			WorkID:       first.WorkID,
			EpochID:      first.EpochID,
			State:        sealingStateDataSuspect,
			PendingCount: len(candidates),
			ErrorCode:    i18n.HistorySealingWritebackFailed,
			CanDiscard:   true,
			UpdatedAt:    nowText,
		}
		return
	}
	if errCode, failed := st.failedWork[first.WorkID]; failed {
		st.op = historySealingOperation{
			StoreID:      first.StoreID,
			WorkID:       first.WorkID,
			EpochID:      first.EpochID,
			State:        sealingStateFailed,
			PendingCount: len(candidates),
			ErrorCode:    errCode,
			CanRetry:     true,
			CanDiscard:   true,
			UpdatedAt:    nowText,
		}
		return
	}
	if st.pausedWork[first.WorkID] {
		st.op = historySealingOperation{
			StoreID:      first.StoreID,
			WorkID:       first.WorkID,
			EpochID:      first.EpochID,
			State:        sealingStatePaused,
			PendingCount: len(candidates),
			CanRetry:     true,
			UpdatedAt:    nowText,
		}
		return
	}
	st.op = historySealingOperation{
		StoreID:      first.StoreID,
		WorkID:       first.WorkID,
		EpochID:      first.EpochID,
		State:        sealingStateQueued,
		Phase:        "preparing",
		PendingCount: len(candidates),
		CanPause:     true,
		UpdatedAt:    nowText,
	}
}

func mergeSealingCandidates(udid string, points []backupstore.Point, preserved []preservedWorkRecord) []sealingCandidate {
	byWork := make(map[string]sealingCandidate, len(points)+len(preserved))
	for _, p := range points {
		confirmed, _ := sealingTransferConfidence(p)
		byWork[p.StoreID+"/"+p.ID] = sealingCandidate{
			UDID:              udid,
			StoreID:           p.StoreID,
			WorkID:            p.ID,
			EpochID:           p.EpochID,
			Point:             p,
			Preserved:         false,
			TransferConfirmed: confirmed,
		}
	}
	for _, rec := range preserved {
		key := rec.StoreID + "/" + rec.WorkID
		if _, exists := byWork[key]; exists {
			continue
		}
		byWork[key] = sealingCandidate{
			UDID:              udid,
			StoreID:           rec.StoreID,
			WorkID:            rec.WorkID,
			EpochID:           rec.Point.EpochID,
			Point:             rec.Point,
			Preserved:         true,
			TransferConfirmed: rec.TransferConfirmed,
		}
	}
	out := make([]sealingCandidate, 0, len(byWork))
	for _, item := range byWork {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Point.CompletedAt.Equal(out[j].Point.CompletedAt) {
			return out[i].Point.CompletedAt.Before(out[j].Point.CompletedAt)
		}
		if out[i].StoreID != out[j].StoreID {
			return out[i].StoreID < out[j].StoreID
		}
		return out[i].WorkID < out[j].WorkID
	})
	return out
}

func (app *application) newSealingAttemptID() string {
	if id, err := backupstore.NewID(); err == nil {
		return id
	}
	return fmt.Sprintf("seal-%d", app.nowTime().UnixNano())
}

// runForegroundHistorySealing 在正常备份的 finishBackupHistory 中执行两遍可取消封存，
// 不设 6 小时总截止时间，按设备独占 → 全局 m.slot → Store.opMu 顺序获取资源，并向内存快照与 SSE 推送进度。
func (app *application) runForegroundHistorySealing(job *backupJob, run *backupHistoryRun, check *backupCheckResult, at time.Time) {
	c := app.sealingController()
	attemptID := app.newSealingAttemptID()
	parentCtx := app.rootCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	sealCtx, sealCancel := context.WithCancel(parentCtx)
	doneCh := make(chan struct{})
	defer close(doneCh)

	c.mu.Lock()
	st := c.deviceUnsafe(job.udid)
	// 若用户在快检窗口内已暂停了该已暂存副本，必须尊重暂停请求，绝不清除暂停标记后继续发布。
	if st.pausedWork[run.work.ID] {
		st.op = historySealingOperation{
			AttemptID:    attemptID,
			StoreID:      run.state.StoreID,
			WorkID:       run.work.ID,
			EpochID:      run.state.EpochID,
			State:        sealingStatePaused,
			PendingCount: max(1, st.op.PendingCount),
			CanRetry:     true,
			UpdatedAt:    app.sealingUpdatedAt(),
		}
		c.mu.Unlock()
		sealCancel()
		app.setHistoryJobState(job, "paused")
		app.addInfoLog(job.udid, fmt.Sprintf("event=backup.history_sealing_paused store_id=%s work_id=%s", run.state.StoreID, run.work.ID))
		app.broadcastStatus()
		return
	}
	st.foregroundActive = true
	st.foregroundJobID = job.id
	st.activeCancel = sealCancel
	st.activeDone = doneCh
	delete(st.failedWork, run.work.ID)
	st.op = historySealingOperation{
		AttemptID:    attemptID,
		StoreID:      run.state.StoreID,
		WorkID:       run.work.ID,
		EpochID:      run.state.EpochID,
		State:        sealingStateRunning,
		Phase:        "preparing",
		PendingCount: 1,
		CanPause:     true,
		UpdatedAt:    app.sealingUpdatedAt(),
	}
	c.mu.Unlock()
	app.broadcastStatus()

	defer func() {
		sealCancel()
		c.mu.Lock()
		if cur := c.devices[job.udid]; cur != nil && cur.op.AttemptID == attemptID {
			cur.foregroundActive = false
			cur.foregroundJobID = ""
			cur.activeCancel = nil
			cur.activeDone = nil
		} else if cur != nil && cur.foregroundJobID == job.id {
			cur.foregroundActive = false
			cur.foregroundJobID = ""
		}
		c.mu.Unlock()
	}()

	gen := run.generation
	app.setHistoryJobPhase(job, "commit", "")
	var err error
	if check.State == "passed" {
		genCtx, genCancel := context.WithTimeout(sealCtx, sealingGenerationTimeout)
		gen, err = app.generationForHistoryResult(genCtx, job.udid, run.work.Directory, gen)
		genCancel()
	}

	var saved backupstore.Point
	if err == nil {
		app.mu.RLock()
		m := app.backupStorage
		app.mu.RUnlock()
		if m == nil {
			err = backupstore.ErrUncertain
		} else {
			var releaseAllWarm func()
			releaseAllWarm, err = app.warmController().blockAndPreempt(sealCtx, "")
			if err == nil {
				select {
				case m.slot <- struct{}{}:
					saved, err = run.store.CommitWithOptions(sealCtx, run.work.ID, app.historyPoint(run.state, gen, at, *check), backupstore.CommitOptions{
						SyncConcurrency: backupstore.DefaultSealSyncConcurrency,
						Progress: func(p backupstore.CommitProgress) {
							app.updateSealingProgress(job.udid, attemptID, p)
						},
					})
					<-m.slot
				case <-sealCtx.Done():
					err = sealCtx.Err()
				}
				releaseAllWarm()
			}
		}
	}

	if err != nil {
		app.handleSealingFailure(job.udid, run.state.StoreID, run.work.ID, run.state.EpochID, attemptID, err, job)
		return
	}

	// 可靠提交已完成，立即清空该 work 的封存内存条目（后续引用保存或 GC 失败绝不能再暴露可清理 work ID）。
	c.clearWorkState(job.udid, attemptID, run.work.ID)
	app.broadcastStatus()

	// 可靠提交后立即记录点 ID，后续引用保存或清理失败不能抹去已保存的事实。
	app.setHistoryJobPhase(job, "reference", saved.ID)
	if saved.State == "normal" {
		run.state.LatestStore, run.state.LatestPoint = saved.StoreID, saved.ID
		run.state.CurrentDeleted = false
		run.state.CurrentReset = false
		err = app.backupStorage.saveDevice(job.udid, run.state)
	}
	if err == nil {
		app.setHistoryJobPhase(job, "cleanup", saved.ID)
		gcCtx, gcCancel := context.WithTimeout(parentCtx, historyIOTimeout)
		err = app.collectBackupHistory(gcCtx, job.udid, run.state, gen)
		gcCancel()
	}
	if err != nil {
		jobState := "failed"
		if errors.Is(err, backupstore.ErrUncertain) {
			jobState = "uncertain"
		}
		app.setHistoryJobState(job, jobState)
		app.addErrorLog(job.udid, fmt.Sprintf("event=backup.history_save_failed job_id=%s point_id=%s error=%v", job.id, saved.ID, err))
		return
	}

	state := "saved"
	if saved.State == "pending" {
		state = "pending"
	}
	app.setHistoryJobPhase(job, "completed", saved.ID)
	app.setHistoryJobState(job, state)
	freshness := "stale"
	if saved.State == "normal" {
		freshness = "current"
	}
	app.bindPointCheckResult(parentCtx, job.udid, run.state.Root, filepath.Join(filepath.Dir(filepath.Dir(run.work.Parent)), "objects", saved.ID), saved, check, freshness)
	if app.backupJobRecords != nil {
		app.backupJobRecords.setCheck(job.id, *check)
	}
	app.addInfoLog(job.udid, fmt.Sprintf("event=backup.history_sealing_completed store_id=%s work_id=%s point_id=%s state=%s bytes=%d", saved.StoreID, run.work.ID, saved.ID, saved.State, saved.Bytes))
}

func (app *application) updateSealingProgress(udid, attemptID string, progress backupstore.CommitProgress) {
	c := app.sealingController()
	c.mu.Lock()
	st := c.devices[udid]
	if st == nil || st.op.AttemptID != attemptID {
		c.mu.Unlock()
		return
	}
	st.op.ScannedFiles = progress.ScannedFiles
	st.op.SyncedFiles = progress.SyncedFiles
	st.op.Bytes = progress.Bytes
	st.op.UpdatedAt = app.sealingUpdatedAt()
	if st.op.State == sealingStateRunning {
		st.op.Phase = progress.Phase
		// 进入不可逆短尾（publishing）后在同一 c.mu 锁边界内关闭暂停受理。
		if progress.Phase == "publishing" {
			st.op.CanPause = false
		}
	}
	c.mu.Unlock()
	app.broadcastStatus()
}

func (app *application) handleSealingFailure(udid, storeID, workID, epochID, attemptID string, err error, job *backupJob) {
	c := app.sealingController()
	nowText := app.sealingUpdatedAt()
	rootCancelled := app.rootCtx != nil && app.rootCtx.Err() != nil

	switch {
	case errors.Is(err, backupstore.ErrSyncWriteback):
		c.mu.Lock()
		st := c.deviceUnsafe(udid)
		st.suspectWork[workID] = true
		delete(st.pausedWork, workID)
		delete(st.failedWork, workID)
		st.op = historySealingOperation{
			AttemptID:    attemptID,
			StoreID:      storeID,
			WorkID:       workID,
			EpochID:      epochID,
			State:        sealingStateDataSuspect,
			PendingCount: max(1, st.op.PendingCount),
			ErrorCode:    i18n.HistorySealingWritebackFailed,
			CanDiscard:   true,
			UpdatedAt:    nowText,
		}
		c.mu.Unlock()
		if job != nil {
			app.setHistoryJobState(job, "failed")
		}
		app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_suspect store_id=%s work_id=%s error=%v", storeID, workID, err))

	case (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && !rootCancelled:
		c.mu.Lock()
		st := c.deviceUnsafe(udid)
		st.pausedWork[workID] = true
		delete(st.failedWork, workID)
		st.op = historySealingOperation{
			AttemptID:    attemptID,
			StoreID:      storeID,
			WorkID:       workID,
			EpochID:      epochID,
			State:        sealingStatePaused,
			PendingCount: max(1, st.op.PendingCount),
			CanRetry:     true,
			UpdatedAt:    nowText,
		}
		c.mu.Unlock()
		if job != nil {
			app.setHistoryJobState(job, "paused")
		}
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_sealing_paused store_id=%s work_id=%s", storeID, workID))

	case rootCancelled && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		// 进程正在关停：保持 queued 态，重启后自动续跑。
		c.mu.Lock()
		st := c.deviceUnsafe(udid)
		st.op.State = sealingStateQueued
		st.op.CanPause = false
		st.op.UpdatedAt = nowText
		c.mu.Unlock()
		if job != nil {
			app.setHistoryJobState(job, "uncertain")
		}
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_sealing_interrupted_shutdown store_id=%s work_id=%s", storeID, workID))

	default:
		code := historyPolicyErrorCode(err, i18n.HistoryUnavailable)
		c.mu.Lock()
		st := c.deviceUnsafe(udid)
		st.failedWork[workID] = code
		delete(st.pausedWork, workID)
		st.op = historySealingOperation{
			AttemptID:    attemptID,
			StoreID:      storeID,
			WorkID:       workID,
			EpochID:      epochID,
			State:        sealingStateFailed,
			PendingCount: max(1, st.op.PendingCount),
			ErrorCode:    code,
			CanRetry:     true,
			CanDiscard:   true,
			UpdatedAt:    nowText,
		}
		c.mu.Unlock()
		if job != nil {
			jobState := "failed"
			if errors.Is(err, backupstore.ErrUncertain) {
				jobState = "uncertain"
			}
			app.setHistoryJobState(job, jobState)
		}
		app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_failed store_id=%s work_id=%s code=%s error=%v", storeID, workID, code, err))
	}
	app.broadcastStatus()
}

// historySealingResumeLoop 在 HTTP 服务启动后异步运行，自动对所有未暂停、未持久失败的待整理副本完成归档，
// 多设备严格串行化并通过 m.slot 保护 NAS/HDD 不并发打爆寻道。
func (app *application) historySealingResumeLoop(ctx context.Context) {
	c := app.sealingController()
	for {
		if ctx.Err() != nil {
			return
		}
		retryAfterBusy := app.runSealingResumePass(ctx)
		if ctx.Err() != nil {
			return
		}
		if retryAfterBusy {
			delay := app.sealingBusyRetryDelay
			if delay <= 0 {
				delay = sealingBusyRetryDefault
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-c.wakeCh:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		c.idlePasses.Add(1)
		select {
		case <-ctx.Done():
			return
		case <-c.wakeCh:
		}
	}
}

func scanHasBusyOrUncertain(scan sealingWorkScan) bool {
	if len(scan.RecoverableUncertain) > 0 {
		return true
	}
	for _, err := range scan.OpenStoreErrors {
		if errors.Is(err, backupstore.ErrBusy) {
			return true
		}
	}
	return false
}

func ensureStoreRecovered(ctx context.Context, store *backupstore.Store) error {
	if _, probeErr := store.ReadSnapshot(); errors.Is(probeErr, backupstore.ErrUncertain) {
		_, err := store.Recover(ctx)
		return err
	}
	return nil
}

func (app *application) updateJobRecordHistorySaved(saved backupstore.Point) {
	if app.backupJobRecords == nil || saved.JobID == "" {
		return
	}
	hState := "saved"
	if saved.State == "pending" {
		hState = "pending"
	}
	recStore := app.backupJobRecords
	recStore.mu.Lock()
	if r := recStore.records[saved.JobID]; r != nil && !recStore.closed {
		r.Summary.PointID = saved.ID
		r.Summary.HistoryCommitted = true
		r.Summary.HistoryPhase = "completed"
		r.Summary.HistoryState = hState
		recStore.changedUnsafe(r)
	}
	recStore.mu.Unlock()
	recStore.signal()
}

func (app *application) bindPointCheckResult(ctx context.Context, udid, storeRoot, objectDir string, saved backupstore.Point, check *backupCheckResult, freshness string) {
	srcCtx, srcCancel := context.WithTimeout(ctx, sealingGenerationTimeout)
	src, sourceErr := resolveBackupIndexSourceAt(srcCtx, udid, objectDir)
	srcCancel()
	if sourceErr == nil {
		check.SourceRef = "point:" + saved.ID
		check.SourceKey = indexDigest(filepath.Clean(storeRoot) + "\x00" + udid)
		check.SourceIdentity = src.Identity
		check.SourceFingerprint = src.Fingerprint
		check.Freshness = freshness
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	app.markCheckSourceUnsafe(udid, check)
	if app.backupCheckResults == nil {
		app.backupCheckResults = make(map[string]backupCheckResult)
	}
	app.backupCheckResults[udid] = *check
}

func (app *application) backfillRecoveredPoint(udid string, devState historyDeviceState, saved backupstore.Point) {
	if saved.State == "normal" && !saved.CompletionUnknown && (devState.EpochID == "" || devState.EpochID == saved.EpochID) {
		app.advanceLastBackupMonotonic(udid, saved.CompletedAt)
	}
	app.updateJobRecordHistorySaved(saved)
}

// backfillStartupRecoveredPoints 在启动阶段打开 backupJobRecords 后，
// 为 recoverBackupStorage 期间由 Store.Recover 直接发布完成的 ready 点补写任务记录与 LastBackup。
func (app *application) backfillStartupRecoveredPoints() {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return
	}
	type recoveredStore struct {
		udid      string
		store     *backupstore.Store
		recovered []string
	}
	m.mu.Lock()
	var items []recoveredStore
	for _, loc := range m.locations.Stores {
		rep := m.recovery[loc.ID]
		st := m.stores[loc.ID]
		if st != nil && len(rep.Recovered) > 0 {
			items = append(items, recoveredStore{
				udid:      loc.UDID,
				store:     st,
				recovered: append([]string(nil), rep.Recovered...),
			})
		}
	}
	m.mu.Unlock()
	for _, item := range items {
		snap, err := item.store.ReadSnapshot()
		if err != nil {
			continue
		}
		devState, _ := m.deviceState(item.udid)
		for _, pid := range item.recovered {
			if pt, ok := snap.Points[pid]; ok {
				app.backfillRecoveredPoint(item.udid, devState, pt)
			}
		}
	}
}

// recoverUncertainStoresForDevice 严格按 设备独占 (sealingInProgress) → 全局 m.slot → Store.Recover
// 顺序在线恢复提交尾部中断留下的不确定库，遇到活跃读租约 ErrBusy 时返回 busy=true 触发退避重扫。
func (app *application) recoverUncertainStoresForDevice(ctx context.Context, m *backupStorage, udid string, storeIDs []string) (recoveredAny, busy bool, failErr error) {
	app.mu.Lock()
	if app.deviceRemovalBlockedUnsafe(udid) != nil ||
		app.backupInProgress[udid] ||
		app.sealingInProgress[udid] ||
		app.checkInProgress[udid] {
		app.mu.Unlock()
		return false, true, nil
	}
	if app.sealingInProgress == nil {
		app.sealingInProgress = map[string]bool{}
	}
	app.sealingInProgress[udid] = true
	app.mu.Unlock()

	defer func() {
		app.mu.Lock()
		delete(app.sealingInProgress, udid)
		app.mu.Unlock()
	}()

	releaseAllWarm, wErr := app.warmController().blockAndPreempt(ctx, "")
	if wErr != nil {
		return false, false, wErr
	}
	defer releaseAllWarm()

	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-ctx.Done():
		return false, false, ctx.Err()
	}

	sortedIDs := append([]string(nil), storeIDs...)
	sort.Strings(sortedIDs)
	var recoveredPoints []backupstore.Point
	for _, storeID := range sortedIDs {
		if ctx.Err() != nil {
			return recoveredAny, busy, ctx.Err()
		}
		store, err := m.store(storeID)
		if err != nil {
			if failErr == nil {
				failErr = err
			}
			continue
		}
		report, recErr := store.Recover(ctx)
		if recErr != nil {
			if errors.Is(recErr, backupstore.ErrBusy) {
				busy = true
				continue
			}
			app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_store_recover_failed store_id=%s error=%v", storeID, recErr))
			if failErr == nil {
				failErr = recErr
			}
			continue
		}
		if len(report.Recovered) > 0 {
			recoveredAny = true
			if snap, sErr := store.ReadSnapshot(); sErr == nil {
				for _, pid := range report.Recovered {
					if pt, ok := snap.Points[pid]; ok {
						recoveredPoints = append(recoveredPoints, pt)
					}
				}
			}
		}
	}
	if recoveredAny {
		devState, recErr := m.reconcileHistoryLatest(udid)
		if recErr != nil {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_sealing_reconcile_failed error=%v", recErr))
		}
		// 对 Recover 直接发布完成的 ready 点同样回填任务记录与 LastBackup，避免点已可用而任务仍显未保存。
		for _, saved := range recoveredPoints {
			app.backfillRecoveredPoint(udid, devState, saved)
		}
		app.wakeBackupIndex()
	}
	return recoveredAny, busy, failErr
}

// finishPendingDiscardsForDevice 收尾已被 DiscardSealingWork 持久降级（phase=work, ExplicitDelete=true）
// 但此前删树失败的目录；若仍持续失败则保持可见可丢弃快照，避免后台恢复后 HTTP 重试入口消失。
func (app *application) finishPendingDiscardsForDevice(ctx context.Context, m *backupStorage, udid string, items []pendingDiscardRecord) (busy bool) {
	app.mu.Lock()
	if app.deviceRemovalBlockedUnsafe(udid) != nil ||
		app.backupInProgress[udid] ||
		app.sealingInProgress[udid] ||
		app.checkInProgress[udid] {
		app.mu.Unlock()
		return true
	}
	if app.sealingInProgress == nil {
		app.sealingInProgress = map[string]bool{}
	}
	app.sealingInProgress[udid] = true
	app.mu.Unlock()

	defer func() {
		app.mu.Lock()
		delete(app.sealingInProgress, udid)
		app.mu.Unlock()
		app.broadcastStatus()
	}()

	releaseAllWarm, wErr := app.warmController().blockAndPreempt(ctx, "")
	if wErr != nil {
		return false
	}
	defer releaseAllWarm()

	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-ctx.Done():
		return false
	}

	c := app.sealingController()
	for _, item := range items {
		if ctx.Err() != nil {
			return busy
		}
		store, err := m.store(item.StoreID)
		if err != nil {
			continue
		}
		if err = store.DiscardSealingWork(ctx, item.WorkID); err != nil {
			if errors.Is(err, backupstore.ErrBusy) {
				busy = true
				continue
			}
			code := historyPolicyErrorCode(err, i18n.HistoryUnavailable)
			c.mu.Lock()
			st := c.deviceUnsafe(udid)
			if !st.foregroundActive && st.op.State != sealingStateDiscarding {
				st.op = historySealingOperation{
					StoreID:      item.StoreID,
					WorkID:       item.WorkID,
					State:        sealingStateFailed,
					PendingCount: max(1, len(items)),
					ErrorCode:    code,
					CanDiscard:   true,
					UpdatedAt:    app.sealingUpdatedAt(),
				}
			}
			c.mu.Unlock()
			app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_discard_failed store_id=%s work_id=%s error=%v", item.StoreID, item.WorkID, err))
			continue
		}
		m.clearPreservedWork(item.StoreID, item.WorkID)
		c.clearWorkState(udid, "", item.WorkID)
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_sealing_discarded store_id=%s work_id=%s", item.StoreID, item.WorkID))
	}
	return busy
}

func (app *application) discoverAllSealingCandidates(ctx context.Context) ([]sealingCandidate, bool) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	if m.uncertain {
		m.mu.Unlock()
		return nil, false
	}
	udidSet := map[string]struct{}{}
	for udid := range m.locations.Devices {
		udidSet[udid] = struct{}{}
	}
	for _, loc := range m.locations.Stores {
		udidSet[loc.UDID] = struct{}{}
	}
	m.mu.Unlock()

	udids := make([]string, 0, len(udidSet))
	for udid := range udidSet {
		udids = append(udids, udid)
	}
	sort.Strings(udids)

	var (
		all            []sealingCandidate
		retryAfterBusy bool
	)
	c := app.sealingController()
	for _, udid := range udids {
		if ctx.Err() != nil {
			return all, retryAfterBusy
		}
		if app.deviceRemovalBlock(udid) != nil {
			continue
		}
		scan, err := m.scanSealingWork(ctx, udid, false)
		if err != nil {
			continue
		}
		var recoverErr error
		if len(scan.RecoverableUncertain) > 0 {
			// 若该设备已明确停在 failed/paused/data_suspect 态等待人工操作，后台循环不再自旋触发 Recover，
			// 直到用户点击重试（转回 queued）或容器重启（内存状态为空）再执行在线恢复。
			c.mu.Lock()
			st := c.devices[udid]
			parked := st != nil && (st.op.State == sealingStateFailed || st.op.State == sealingStatePaused || st.op.State == sealingStateDataSuspect)
			c.mu.Unlock()
			if parked {
				continue
			}
			_, recBusy, recErr := app.recoverUncertainStoresForDevice(ctx, m, udid, scan.RecoverableUncertain)
			if recBusy {
				retryAfterBusy = true
			}
			recoverErr = recErr
			if ctx.Err() != nil {
				return all, retryAfterBusy
			}
			if rescan, rescanErr := m.scanSealingWork(ctx, udid, false); rescanErr == nil {
				scan = rescan
			}
		}
		if len(scan.PendingDiscard) > 0 {
			if discBusy := app.finishPendingDiscardsForDevice(ctx, m, udid, scan.PendingDiscard); discBusy {
				retryAfterBusy = true
			}
			if ctx.Err() != nil {
				return all, retryAfterBusy
			}
			if rescan, rescanErr := m.scanSealingWork(ctx, udid, false); rescanErr == nil {
				scan = rescan
			}
		}
		candidates := mergeSealingCandidates(udid, scan.Sealing, scan.PreservedWork)
		if len(scan.PendingDiscard) > 0 && len(candidates) == 0 {
			// 仍有未清理完的显式丢弃目录：保留可重试清理的界面快照，不清空 st.op。
			continue
		}
		if scanHasBusyOrUncertain(scan) {
			retryAfterBusy = true
			if len(candidates) == 0 {
				// 库仍处于活跃读租约忙碌或暂不可恢复状态时，保留已知界面快照并安排退避重扫，避免任务凭空消失。
				if recoverErr != nil && !errors.Is(recoverErr, context.Canceled) && !errors.Is(recoverErr, context.DeadlineExceeded) {
					c.mu.Lock()
					if st := c.devices[udid]; st != nil && st.op.State == sealingStateQueued {
						code := historyPolicyErrorCode(recoverErr, i18n.HistoryUnavailable)
						st.failedWork[st.op.WorkID] = code
						st.op.State = sealingStateFailed
						st.op.Phase = ""
						st.op.ErrorCode = code
						st.op.CanPause = false
						st.op.CanRetry = true
						st.op.CanDiscard = true
						st.op.UpdatedAt = app.sealingUpdatedAt()
						c.mu.Unlock()
						app.broadcastStatus()
						continue
					}
					c.mu.Unlock()
				}
				continue
			}
		}
		if len(scan.OpenStoreErrors) > 0 && len(candidates) == 0 {
			continue
		}
		app.seedSealingSnapshots(udid, scan.Sealing, scan.PreservedWork)
		all = append(all, candidates...)
	}
	return all, retryAfterBusy
}

func (app *application) runSealingResumePass(ctx context.Context) (retryAfterBusy bool) {
	c := app.sealingController()
	candidates, discoverBusy := app.discoverAllSealingCandidates(ctx)
	retryAfterBusy = discoverBusy
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return false
		}
		c.mu.Lock()
		st := c.deviceUnsafe(cand.UDID)
		skip := st.foregroundActive ||
			st.pausedWork[cand.WorkID] ||
			st.suspectWork[cand.WorkID] ||
			st.failedWork[cand.WorkID] != "" ||
			st.op.State == sealingStateDiscarding
		c.mu.Unlock()
		if skip {
			continue
		}
		_, suspect := sealingTransferConfidence(cand.Point)
		if suspect {
			c.mu.Lock()
			st := c.deviceUnsafe(cand.UDID)
			st.suspectWork[cand.WorkID] = true
			st.op = historySealingOperation{
				StoreID:      cand.StoreID,
				WorkID:       cand.WorkID,
				EpochID:      cand.EpochID,
				State:        sealingStateDataSuspect,
				PendingCount: max(1, st.op.PendingCount),
				ErrorCode:    i18n.HistorySealingWritebackFailed,
				CanDiscard:   true,
				UpdatedAt:    app.sealingUpdatedAt(),
			}
			c.mu.Unlock()
			app.broadcastStatus()
			continue
		}
		busy := app.resumeSingleSealingCandidate(ctx, cand)
		if busy {
			retryAfterBusy = true
		}
	}
	return retryAfterBusy
}

func (app *application) resumeSingleSealingCandidate(ctx context.Context, cand sealingCandidate) (retryAfterBusy bool) {
	app.mu.Lock()
	if app.deviceRemovalBlockedUnsafe(cand.UDID) != nil ||
		app.backupInProgress[cand.UDID] ||
		app.sealingInProgress[cand.UDID] ||
		app.checkInProgress[cand.UDID] {
		app.mu.Unlock()
		return true
	}
	if app.sealingInProgress == nil {
		app.sealingInProgress = map[string]bool{}
	}
	app.sealingInProgress[cand.UDID] = true
	m := app.backupStorage
	app.mu.Unlock()

	scheduleWarm := false
	defer func() {
		if scheduleWarm {
			app.warmController().schedule(cand.UDID)
		}
	}()
	defer func() {
		app.mu.Lock()
		delete(app.sealingInProgress, cand.UDID)
		app.mu.Unlock()
		app.broadcastStatus()
	}()

	if m == nil {
		return false
	}

	c := app.sealingController()
	attemptID := app.newSealingAttemptID()
	sealCtx, sealCancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	defer close(doneCh)

	c.mu.Lock()
	st := c.deviceUnsafe(cand.UDID)
	if st.pausedWork[cand.WorkID] || st.failedWork[cand.WorkID] != "" || st.suspectWork[cand.WorkID] {
		c.mu.Unlock()
		sealCancel()
		return false
	}
	st.activeCancel = sealCancel
	st.activeDone = doneCh
	st.op = historySealingOperation{
		AttemptID:    attemptID,
		StoreID:      cand.StoreID,
		WorkID:       cand.WorkID,
		EpochID:      cand.EpochID,
		State:        sealingStateRunning,
		Phase:        "preparing",
		PendingCount: max(1, st.op.PendingCount),
		CanPause:     true,
		UpdatedAt:    app.sealingUpdatedAt(),
	}
	c.mu.Unlock()
	app.broadcastStatus()

	defer func() {
		sealCancel()
		c.mu.Lock()
		if cur := c.devices[cand.UDID]; cur != nil && cur.op.AttemptID == attemptID {
			cur.activeCancel = nil
			cur.activeDone = nil
		}
		c.mu.Unlock()
	}()

	// 严格遵守锁序：设备独占 (sealingInProgress) → 抢占后台预热 → 可取消获取全局 m.slot → Store.opMu → Store.mu。
	releaseAllWarm, wErr := app.warmController().blockAndPreempt(sealCtx, "")
	if wErr != nil {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, wErr, nil)
		return false
	}
	defer releaseAllWarm()

	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-sealCtx.Done():
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, sealCtx.Err(), nil)
		return false
	}

	store, err := m.store(cand.StoreID)
	if err != nil {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, err, nil)
		return false
	}

	// 若 Store 处于 ErrUncertain，先执行在线 Recover；遇到读租约 ErrBusy 则退避重试而非直接判失败。
	if recErr := ensureStoreRecovered(sealCtx, store); recErr != nil {
		if errors.Is(recErr, backupstore.ErrBusy) {
			c.mu.Lock()
			if cur := c.devices[cand.UDID]; cur != nil && cur.op.AttemptID == attemptID {
				cur.op.State = sealingStateQueued
				cur.op.Phase = "preparing"
				cur.op.CanPause = true
				cur.op.UpdatedAt = app.sealingUpdatedAt()
			}
			c.mu.Unlock()
			app.broadcastStatus()
			return true
		}
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, recErr, nil)
		return false
	}

	// 若来源于进程内 StageSealing 失败的 preservedWork，先核对事务并在必要时补做 StageSealing。
	if cand.Preserved {
		sealingPoints, sErr := store.SealingWork()
		if sErr != nil {
			app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, sErr, nil)
			return false
		}
		alreadySealing := false
		for _, sp := range sealingPoints {
			if sp.ID == cand.WorkID {
				cand.Point = sp
				alreadySealing = true
				break
			}
		}
		if !alreadySealing {
			if stageErr := store.StageSealing(cand.WorkID, cand.Point); stageErr != nil {
				app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, stageErr, nil)
				return false
			}
		}
		m.clearPreservedWork(cand.StoreID, cand.WorkID)
	}

	// 重新核对磁盘最新 sealing 事务，确保不续跑已发布、已放弃或已标记可疑的项。
	sealingPoints, err := store.SealingWork()
	if err != nil {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, err, nil)
		return false
	}
	var txPoint backupstore.Point
	found := false
	for _, sp := range sealingPoints {
		if sp.ID == cand.WorkID {
			txPoint = sp
			found = true
			break
		}
	}
	if !found {
		m.clearPreservedWork(cand.StoreID, cand.WorkID)
		c.clearWorkState(cand.UDID, attemptID, cand.WorkID)
		app.refreshDeviceSealingSnapshot(ctx, cand.UDID)
		return false
	}
	confirmed, suspect := sealingTransferConfidence(txPoint)
	if suspect {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, backupstore.ErrSyncWriteback, nil)
		return false
	}

	// 定位 work/<id> 并运行有界 30 秒快检与代际检测。
	storePath, ok := m.storePath(cand.StoreID)
	if !ok {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, backupstore.ErrUncertain, nil)
		return false
	}
	workParent := filepath.Join(storePath, "work", cand.WorkID)
	workDir := filepath.Join(workParent, cand.UDID)

	qcCtx, qcCancel := context.WithTimeout(sealCtx, backupQuickCheckTimeout)
	qcResult := app.checkBackupSourceAt(qcCtx, cand.UDID, workParent, "quick")
	qcCancel()
	if sealCtx.Err() != nil {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, sealCtx.Err(), nil)
		return false
	}

	patch := backupstore.ResumePatch{
		Generation: txPoint.Generation,
		State:      "pending",
		Check:      historyCheckEvidence(qcResult),
	}
	if confirmed && qcResult.State == "passed" {
		// 待封存期间应用内写门禁已阻断改密；与前台封存统一走 generationForHistoryResult，
		// 避免备份前既有 Pending 被误判分叉而卡死增量基线。
		genCtx, genCancel := context.WithTimeout(sealCtx, sealingGenerationTimeout)
		gen, genErr := app.generationForHistoryResult(genCtx, cand.UDID, workDir, txPoint.Generation)
		genCancel()
		if genErr != nil {
			app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, genErr, nil)
			return false
		}
		patch.Generation = gen
		patch.State = "normal"
	} else {
		// 未确认传输（sync_started 硬重启 / OutputDamaged / 旧版事务）或快检未通过时，严格以 pending 归档，
		// 且按 Point.Validate 约束确保 Check.State 为 issues 或 unavailable。
		patch.State = "pending"
		if patch.Check.State == "passed" || patch.Check.State == "" {
			patch.Check.State = "unavailable"
			patch.Check.Reason = backupstore.SealingReasonTransferUnconfirmed
		}
		if patch.Check.Scope == "" {
			patch.Check.Scope = "quick"
		}
		if patch.Check.CheckedAt.IsZero() {
			patch.Check.CheckedAt = app.nowTime().UTC()
		}
	}

	app.addInfoLog(cand.UDID, fmt.Sprintf("event=backup.history_sealing_started store_id=%s work_id=%s attempt_id=%s confirmed=%t target_state=%s", cand.StoreID, cand.WorkID, attemptID, confirmed, patch.State))

	saved, err := store.ResumeCommit(sealCtx, cand.WorkID, patch, backupstore.CommitOptions{
		SyncConcurrency: backupstore.DefaultSealSyncConcurrency,
		Progress: func(p backupstore.CommitProgress) {
			app.updateSealingProgress(cand.UDID, attemptID, p)
		},
	})
	if err != nil {
		app.handleSealingFailure(cand.UDID, cand.StoreID, cand.WorkID, cand.EpochID, attemptID, err, nil)
		return false
	}

	// 可靠发布完成，先清理可能残留的内存保护记录与 running 快照，再刷新其余库快照，
	// 防止同设备另一库因只读租约返回 ErrBusy 时遗留僵尸 running 永久拦住写入。
	m.clearPreservedWork(cand.StoreID, cand.WorkID)
	c.clearWorkState(cand.UDID, attemptID, cand.WorkID)
	app.broadcastStatus()

	if app.finishResumedSealingPoint(ctx, m, cand.UDID, saved, confirmed, qcResult) {
		scheduleWarm = true
	}
	app.refreshDeviceSealingSnapshot(ctx, cand.UDID)
	app.addInfoLog(cand.UDID, fmt.Sprintf("event=backup.history_sealing_completed store_id=%s work_id=%s point_id=%s state=%s bytes=%d", saved.StoreID, cand.WorkID, saved.ID, saved.State, saved.Bytes))
	return false
}

func (app *application) finishResumedSealingPoint(ctx context.Context, m *backupStorage, udid string, saved backupstore.Point, confirmed bool, qc backupCheckResult) bool {
	// 1. 通过 reconcileHistoryLatest 更新 LatestPoint/LatestStore 与迁移完成标记，安全处理多库与旧 Epoch。
	devState, recErr := m.reconcileHistoryLatest(udid)
	if recErr != nil {
		app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_reconcile_failed point_id=%s error=%v", saved.ID, recErr))
	}

	// 2. 仅当有成功证据且本次以 normal 发布、属于当前活跃 Epoch 时单调补写 LastBackup。
	if confirmed && saved.State == "normal" && !saved.CompletionUnknown && (devState.EpochID == "" || devState.EpochID == saved.EpochID) {
		app.advanceLastBackupMonotonic(udid, saved.CompletedAt)
	}

	// 3. 当前 Epoch 匹配时执行保留策略 GC（尽力而为，不抹去已发布事实）。
	if recErr == nil && devState.EpochID != "" && devState.EpochID == saved.EpochID {
		gcCtx, gcCancel := context.WithTimeout(ctx, historyIOTimeout)
		if gcErr := app.collectBackupHistory(gcCtx, udid, devState, saved.Generation); gcErr != nil {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_sealing_gc_failed point_id=%s error=%v", saved.ID, gcErr))
		}
		gcCancel()
	}

	// 4. 按原 JobID 回写历史任务记录，但不重复触发手机传输完成通知。
	app.updateJobRecordHistorySaved(saved)

	// 5. 若该点成为当前最新点，刷新检查结果绑定与索引。
	becameLatest := recErr == nil && devState.LatestPoint == saved.ID && devState.LatestStore == saved.StoreID
	if becameLatest {
		if storePath, ok := m.storePath(saved.StoreID); ok {
			app.bindPointCheckResult(ctx, udid, devState.Root, filepath.Join(storePath, "objects", saved.ID), saved, &qc, "current")
		}
	}
	app.wakeBackupIndex()
	return becameLatest && saved.State == "normal"
}

func (app *application) advanceLastBackupMonotonic(udid string, completedAt time.Time) {
	if completedAt.IsZero() {
		return
	}
	app.configPersistMu.Lock()
	app.mu.Lock()
	cfg := app.configs[udid]
	if cfg == nil || !completedAt.After(cfg.LastBackup) {
		app.mu.Unlock()
		app.configPersistMu.Unlock()
		return
	}
	cfg.LastBackup = completedAt
	if d := app.devices[udid]; d != nil && completedAt.After(d.LastBackup) {
		d.LastBackup = completedAt
	}
	configs := app.backupConfigsSnapshotUnsafe()
	app.mu.Unlock()
	if err := app.configStore.Replace(configs); err != nil {
		app.addWarnLog(udid, fmt.Sprintf("event=backup.history_sealing_last_backup_save_failed error=%v", err))
	}
	app.configPersistMu.Unlock()
	app.resetBackupStaleCooldown(udid, completedAt)
}

func (app *application) refreshDeviceSealingSnapshot(ctx context.Context, udid string) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return
	}
	scan, err := m.scanSealingWork(ctx, udid, false)
	if err != nil {
		return
	}
	if (scanHasBusyOrUncertain(scan) || len(scan.OpenStoreErrors) > 0) && len(scan.Sealing) == 0 && len(scan.PreservedWork) == 0 {
		return
	}
	c := app.sealingController()
	c.mu.Lock()
	st := c.deviceUnsafe(udid)
	st.op = historySealingOperation{}
	c.mu.Unlock()
	app.seedSealingSnapshots(udid, scan.Sealing, scan.PreservedWork)
	app.broadcastStatus()
}

func pauseSealingStateLocked(st *sealingDeviceState, allowQueued bool, nowText string) (historySealingOperation, error) {
	switch st.op.State {
	case sealingStateRunning:
		if st.op.Phase == "publishing" {
			return historySealingOperation{}, backupstore.ErrConflict
		}
		st.pausedWork[st.op.WorkID] = true
		st.op.State = sealingStateStopping
		st.op.CanPause = false
		st.op.CanRetry = false
		st.op.CanDiscard = false
		st.op.UpdatedAt = nowText
		// 在 c.mu 内同步触发 cancel，确保 commitInternal 在 publishing 边界后的 ctx.Err() 立刻可见。
		if st.activeCancel != nil {
			st.activeCancel()
		}
		return st.op, nil
	case sealingStateQueued:
		if !allowQueued {
			return historySealingOperation{}, backupstore.ErrConflict
		}
		st.pausedWork[st.op.WorkID] = true
		st.op.State = sealingStatePaused
		st.op.CanPause = false
		st.op.CanRetry = true
		st.op.CanDiscard = false
		st.op.UpdatedAt = nowText
		return st.op, nil
	case sealingStateStopping, sealingStatePaused:
		return st.op, nil
	default:
		return historySealingOperation{}, backupstore.ErrConflict
	}
}

// requestSealingPause 仅暂停正在运行或排队中的封存，不设置 AutoBackupHold，不删副本。
// 暂停状态仅保留在内存（重启容器后自动恢复后台整理）。
func (app *application) requestSealingPause(udid, attemptID string) (historySealingOperation, error) {
	if err := app.deviceRemovalBlock(udid); err != nil {
		return historySealingOperation{}, err
	}
	c := app.sealingController()
	c.mu.Lock()
	st := c.devices[udid]
	if st == nil || st.op.State == "" || (attemptID != "" && st.op.AttemptID != "" && st.op.AttemptID != attemptID) {
		c.mu.Unlock()
		return historySealingOperation{}, backupstore.ErrConflict
	}
	op, err := pauseSealingStateLocked(st, true, app.sealingUpdatedAt())
	c.mu.Unlock()
	if err != nil {
		return historySealingOperation{}, err
	}
	app.broadcastStatus()
	return op, nil
}

// requestForegroundSealingPause 仅绑定到正在执行前台封存的同一 jobID：
// 非前台封存返回 matched=false（保留原输出收尾的 AutoBackupHold 语义）；已进入 publishing 返回 ErrConflict。
func (app *application) requestForegroundSealingPause(udid, jobID string) (matched bool, err error) {
	if jobID == "" {
		return false, nil
	}
	c := app.sealingController()
	c.mu.Lock()
	st := c.devices[udid]
	if st == nil || !st.foregroundActive || st.foregroundJobID != jobID {
		c.mu.Unlock()
		return false, nil
	}
	_, err = pauseSealingStateLocked(st, false, app.sealingUpdatedAt())
	c.mu.Unlock()
	if err != nil {
		return true, err
	}
	app.broadcastStatus()
	return true, nil
}

// requestSealingRetry 唤醒处于 paused 或 failed 的封存；严禁重试 data_suspect（方案 B：必须清理重来）。
func (app *application) requestSealingRetry(udid, workID string) (historySealingOperation, error) {
	if err := app.deviceRemovalBlock(udid); err != nil {
		return historySealingOperation{}, err
	}
	app.mu.RLock()
	cfg := app.configs[udid]
	m := app.backupStorage
	busy := app.backupInProgress[udid] || app.sealingInProgress[udid] || app.checkInProgress[udid]
	app.mu.RUnlock()
	if cfg == nil && len(app.historyLocations(udid)) == 0 {
		return historySealingOperation{}, errDeviceNotFound
	}
	if m == nil {
		return historySealingOperation{}, backupstore.ErrUncertain
	}
	if busy {
		return historySealingOperation{}, errDeviceBusy
	}

	c := app.sealingController()
	c.mu.Lock()
	st := c.devices[udid]
	if st == nil || st.op.State == "" {
		c.mu.Unlock()
		// 内存为空时尝试做一次即时发现，避免重启后 loop 尚未跑第一轮时误返 409。
		if scan, err := m.scanSealingWork(app.rootCtx, udid, false); err == nil {
			app.seedSealingSnapshots(udid, scan.Sealing, scan.PreservedWork)
		}
		c.mu.Lock()
		st = c.devices[udid]
	}
	if st == nil || st.op.State == "" {
		c.mu.Unlock()
		return historySealingOperation{}, backupstore.ErrConflict
	}
	if workID != "" && st.op.WorkID != workID {
		c.mu.Unlock()
		return historySealingOperation{}, backupstore.ErrConflict
	}
	switch st.op.State {
	case sealingStateDataSuspect:
		c.mu.Unlock()
		return historySealingOperation{}, i18n.NewError(i18n.HistorySealingWritebackFailed, nil)
	case sealingStateRunning, sealingStateStopping, sealingStateDiscarding:
		c.mu.Unlock()
		return historySealingOperation{}, errDeviceBusy
	case sealingStateQueued:
		op := st.op
		c.mu.Unlock()
		c.wake()
		return op, nil
	case sealingStatePaused, sealingStateFailed:
		delete(st.pausedWork, st.op.WorkID)
		delete(st.failedWork, st.op.WorkID)
		st.op.State = sealingStateQueued
		st.op.Phase = "preparing"
		st.op.ErrorCode = ""
		st.op.CanPause = true
		st.op.CanRetry = false
		st.op.CanDiscard = false
		st.op.UpdatedAt = app.sealingUpdatedAt()
		op := st.op
		c.mu.Unlock()
		app.broadcastStatus()
		c.wake()
		return op, nil
	default:
		c.mu.Unlock()
		return historySealingOperation{}, backupstore.ErrConflict
	}
}

// startSealingDiscard 仅允许在 failed 或 data_suspect 状态下显式清理未完成副本，
// 持设备独占后异步删除大目录（避免 HTTP 超时），完成后刷新内存快照解除 409 门禁。
func (app *application) startSealingDiscard(udid, workID string) (historySealingOperation, error) {
	if !backupstore.ValidID(workID) {
		return historySealingOperation{}, backupstore.ErrInvalid
	}
	app.mu.Lock()
	if app.connectionClosed || (app.rootCtx != nil && app.rootCtx.Err() != nil) {
		app.mu.Unlock()
		return historySealingOperation{}, errDeviceBusy
	}
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.Unlock()
		return historySealingOperation{}, err
	}
	if app.backupInProgress[udid] || app.sealingInProgress[udid] || app.checkInProgress[udid] {
		app.mu.Unlock()
		return historySealingOperation{}, errDeviceBusy
	}
	m := app.backupStorage
	if m == nil {
		app.mu.Unlock()
		return historySealingOperation{}, backupstore.ErrUncertain
	}
	if app.sealingInProgress == nil {
		app.sealingInProgress = map[string]bool{}
	}
	app.sealingInProgress[udid] = true
	// 在持 app.mu 且确认未关停时立即登记 sealingWorkers，避免 HTTP 关闭超时与 Wait 竞态。
	app.sealingWorkers.Add(1)
	app.mu.Unlock()

	releaseDevice := func() {
		app.mu.Lock()
		delete(app.sealingInProgress, udid)
		app.mu.Unlock()
		app.broadcastStatus()
	}

	c := app.sealingController()
	c.mu.Lock()
	st := c.devices[udid]
	if st == nil || st.op.WorkID != workID || (st.op.State != sealingStateFailed && st.op.State != sealingStateDataSuspect) {
		c.mu.Unlock()
		releaseDevice()
		app.sealingWorkers.Done()
		return historySealingOperation{}, i18n.NewError(i18n.HistorySealingNotDiscardable, nil)
	}
	prevState := st.op.State
	prevError := st.op.ErrorCode
	prevCanRetry := st.op.CanRetry
	storeID := st.op.StoreID
	epochID := st.op.EpochID
	attemptID := app.newSealingAttemptID()
	st.op = historySealingOperation{
		AttemptID:    attemptID,
		StoreID:      storeID,
		WorkID:       workID,
		EpochID:      epochID,
		State:        sealingStateDiscarding,
		Phase:        "discarding",
		PendingCount: max(1, st.op.PendingCount),
		UpdatedAt:    app.sealingUpdatedAt(),
	}
	op := st.op
	c.mu.Unlock()
	app.broadcastStatus()

	go func() {
		scheduleWarm := false
		defer func() {
			if scheduleWarm {
				app.warmController().schedule(udid)
			}
		}()
		defer app.sealingWorkers.Done()
		defer releaseDevice()

		bgCtx := app.rootCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		restorePrev := func() {
			c.mu.Lock()
			if cur := c.devices[udid]; cur != nil && cur.op.AttemptID == attemptID {
				cur.op.State = prevState
				cur.op.Phase = ""
				cur.op.ErrorCode = prevError
				cur.op.CanDiscard = true
				cur.op.CanRetry = prevCanRetry
				cur.op.UpdatedAt = app.sealingUpdatedAt()
			}
			c.mu.Unlock()
		}
		releaseAllWarm, wErr := app.warmController().blockAndPreempt(bgCtx, "")
		if wErr != nil {
			restorePrev()
			return
		}
		defer releaseAllWarm()
		select {
		case m.slot <- struct{}{}:
			defer func() { <-m.slot }()
		case <-bgCtx.Done():
			restorePrev()
			return
		}

		store, err := m.store(storeID)
		if err == nil {
			err = ensureStoreRecovered(bgCtx, store)
		}
		if err == nil {
			m.mu.Lock()
			preservedRec, wasPreserved := m.preservedWork[storeID][workID]
			m.mu.Unlock()
			// 先移除进程内保护登记再删磁盘目录，杜绝降级失败后被同进程重新推进封存。
			m.clearPreservedWork(storeID, workID)
			err = store.DiscardSealingWork(bgCtx, workID)
			if errors.Is(err, backupstore.ErrConflict) && wasPreserved {
				// StageSealing 首次落盘失败时磁盘仍为 phase=work，走 AbortWork 安全清理。
				err = store.AbortWork(bgCtx, workID)
				if err != nil {
					m.markPreservedWorkRecord(preservedRec)
				}
			}
		}
		if err != nil {
			code := historyPolicyErrorCode(err, i18n.HistoryUnavailable)
			if prevState == sealingStateDataSuspect {
				code = i18n.HistorySealingWritebackFailed
			}
			c.mu.Lock()
			if cur := c.devices[udid]; cur != nil && cur.op.AttemptID == attemptID {
				cur.op.State = prevState
				cur.op.Phase = ""
				cur.op.ErrorCode = code
				cur.op.CanDiscard = true
				cur.op.CanRetry = prevCanRetry
				cur.op.UpdatedAt = app.sealingUpdatedAt()
			}
			c.mu.Unlock()
			app.addErrorLog(udid, fmt.Sprintf("event=backup.history_sealing_discard_failed store_id=%s work_id=%s error=%v", storeID, workID, err))
			return
		}

		c.clearWorkState(udid, attemptID, workID)
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_sealing_discarded store_id=%s work_id=%s", storeID, workID))
		app.refreshDeviceSealingSnapshot(bgCtx, udid)
		scheduleWarm = true
		c.wake()
	}()

	return op, nil
}

// historyCurrentSourceNonBlocking 在设备存在活跃封存时从纯内存状态构造来源展示，避免间接调用持 opMu 的 WorkLocation。
func (app *application) historyCurrentSourceNonBlocking(ctx context.Context, udid string, cfg *backupConfig, st historyDeviceState) (historyCurrentSourceView, string) {
	if op := app.sealingOperationSnapshot(udid); op != nil && (op.State == sealingStateRunning || op.State == sealingStateStopping || op.State == sealingStateDiscarding) {
		if st.CurrentDeleted {
			return historyCurrentSourceView{Kind: "missing", ErrorCode: i18n.BackupIndexMissing}, ""
		}
		if st.LatestPoint != "" {
			return historyCurrentSourceView{Kind: "point", PointID: st.LatestPoint, StoreID: st.LatestStore, Available: true}, ""
		}
		if st.Phase == "disabled" || st.Phase == "enabling" || st.Phase == "disabling" {
			return historyCurrentSourceView{Kind: "current", StoreID: st.WritableStore, Available: st.WritableID != ""}, ""
		}
		return historyCurrentSourceView{Kind: "missing", ErrorCode: i18n.BackupIndexMissing}, ""
	}
	return app.historyCurrentSourceWithDir(ctx, udid, cfg)
}

// historySealingHTTPStatus 将封存控制错误映射为准确的 HTTP 状态码和 i18n 错误码。
func historySealingHTTPStatus(err error) (status int, code string, matched bool) {
	var localized *i18n.Error
	if !errors.As(err, &localized) {
		return 0, "", false
	}
	switch localized.Code {
	case i18n.HistorySealingWritebackFailed, i18n.HistorySealingNotDiscardable:
		return http.StatusConflict, localized.Code, true
	default:
		return 0, "", false
	}
}
