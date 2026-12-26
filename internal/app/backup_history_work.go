package app

import (
	"context"
	"errors"
	"fmt"
	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var (
	errHistoryPendingWork = errors.New("history sealing work pending")
)

func newHistoryAdmissionError(code string, cause error) error {
	err := i18n.NewError(code, nil)
	err.Cause = cause
	return err
}

func historyAdmissionHTTPStatus(err error) (status int, errorCode string, matched bool) {
	var translated *i18n.Error
	if !errors.As(err, &translated) {
		return 0, "", false
	}
	switch translated.Code {
	case i18n.HistoryPendingWork:
		return http.StatusConflict, "history_pending_work", true
	case i18n.HistoryUnavailable:
		return http.StatusServiceUnavailable, "history_unavailable", true
	default:
		return 0, "", false
	}
}

type pendingDiscardRecord struct {
	StoreID string
	WorkID  string
}

type sealingWorkScan struct {
	EpochID              string
	Sealing              []backupstore.Point
	PreservedWork        []preservedWorkRecord
	PendingDiscard       []pendingDiscardRecord
	RecoverableUncertain []string
	StartupUnavailable   map[string]error
	OpenStoreErrors      map[string]error
}

// scanSealingWork 在释放 backupStorage.mu 后扫描该设备全部已登记 Store，
// 遵守锁顺序（禁止 backupStorage.mu → Store.*），单趟原子读取 transactions/ 并区分启动未打开与运行时故障。
func (m *backupStorage) scanSealingWork(ctx context.Context, udid string, allowRecover bool) (sealingWorkScan, error) {
	return m.scanSealingWorkWithMode(ctx, udid, allowRecover, false)
}

func (m *backupStorage) scanSealingWorkWithMode(ctx context.Context, udid string, allowRecover bool, nonBlocking bool) (sealingWorkScan, error) {
	type target struct {
		id            string
		store         *backupstore.Store
		unavailable   error
		recoverFailed bool
		preserved     []preservedWorkRecord
	}
	m.mu.Lock()
	if m.uncertain {
		m.mu.Unlock()
		return sealingWorkScan{}, backupstore.ErrUncertain
	}
	epochID := m.locations.Devices[udid].EpochID
	var targets []target
	for _, location := range m.locations.Stores {
		if location.UDID != udid {
			continue
		}
		var preserved []preservedWorkRecord
		for _, rec := range m.preservedWork[location.ID] {
			if rec.UDID == "" {
				rec.UDID = udid
			}
			preserved = append(preserved, rec)
		}
		sort.Slice(preserved, func(i, j int) bool { return preserved[i].WorkID < preserved[j].WorkID })
		targets = append(targets, target{
			id:            location.ID,
			store:         m.stores[location.ID],
			unavailable:   m.unavailable[location.ID],
			recoverFailed: m.recoverFailed[location.ID],
			preserved:     preserved,
		})
	}
	m.mu.Unlock()

	sort.Slice(targets, func(i, j int) bool { return targets[i].id < targets[j].id })
	scan := sealingWorkScan{EpochID: epochID}
	recordStartupUnavailable := func(id string, err error) {
		if scan.StartupUnavailable == nil {
			scan.StartupUnavailable = map[string]error{}
		}
		if err == nil {
			err = backupstore.ErrUncertain
		}
		scan.StartupUnavailable[id] = err
	}
	recordOpenError := func(id string, err error) {
		if scan.OpenStoreErrors == nil {
			scan.OpenStoreErrors = map[string]error{}
		}
		if err == nil {
			err = backupstore.ErrUncertain
		}
		scan.OpenStoreErrors[id] = err
	}
	for _, t := range targets {
		if t.unavailable != nil || t.store == nil {
			if t.recoverFailed {
				recordOpenError(t.id, t.unavailable)
			} else {
				recordStartupUnavailable(t.id, t.unavailable)
			}
			scan.PreservedWork = append(scan.PreservedWork, t.preserved...)
			continue
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				recordOpenError(t.id, err)
				scan.PreservedWork = append(scan.PreservedWork, t.preserved...)
				continue
			}
		}
		var workScan backupstore.WorkScan
		var err error
		if allowRecover && !nonBlocking {
			workScan, err = t.store.ScanWork()
		} else {
			// 非独占探测及任务登记前准入使用非阻塞 TryScanWork，单次加锁扫描 transactions/，避免阻塞写准入与调度器。
			workScan, err = t.store.TryScanWork()
		}
		if errors.Is(err, backupstore.ErrUncertain) {
			if !allowRecover {
				scan.RecoverableUncertain = append(scan.RecoverableUncertain, t.id)
				scan.PreservedWork = append(scan.PreservedWork, t.preserved...)
				continue
			}
			recCtx := ctx
			if recCtx == nil {
				recCtx = context.Background()
			}
			if _, recErr := t.store.Recover(recCtx); recErr != nil {
				recordOpenError(t.id, recErr)
				scan.PreservedWork = append(scan.PreservedWork, t.preserved...)
				continue
			}
			workScan, err = t.store.ScanWork()
		}
		if err != nil {
			recordOpenError(t.id, err)
			scan.PreservedWork = append(scan.PreservedWork, t.preserved...)
			continue
		}
		scan.Sealing = append(scan.Sealing, workScan.Sealing...)
		for _, id := range workScan.PendingDiscard {
			scan.PendingDiscard = append(scan.PendingDiscard, pendingDiscardRecord{StoreID: t.id, WorkID: id})
		}
		if len(t.preserved) > 0 {
			sealingSet := make(map[string]struct{}, len(workScan.Sealing))
			for _, p := range workScan.Sealing {
				sealingSet[p.ID] = struct{}{}
			}
			uncommittedSet := make(map[string]struct{}, len(workScan.Uncommitted))
			for _, id := range workScan.Uncommitted {
				uncommittedSet[id] = struct{}{}
			}
			// 仅核对快照时的 t.preserved，绝不影响扫描后新登记的内存保护记录。
			for _, rec := range t.preserved {
				if _, inSealing := sealingSet[rec.WorkID]; inSealing {
					m.clearPreservedWork(t.id, rec.WorkID)
					continue
				}
				if _, present := uncommittedSet[rec.WorkID]; present {
					scan.PreservedWork = append(scan.PreservedWork, rec)
					continue
				}
				m.clearPreservedWork(t.id, rec.WorkID)
			}
		}
	}
	return scan, nil
}

func firstSortedError(errs map[string]error) error {
	if len(errs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(errs))
	for id := range errs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return errs[ids[0]]
}

// checkDeviceSealingAdmission 禁止在持有 app.mu、backupStorage.mu 或 configPersistMu 时调用。
// allowRecover=true 仅可在已持有该设备独占写预占时传入。
// allowUnavailableWithoutEpoch=true 仅在目标为关闭/未启用历史时允许：当设备从未建立过历史纪元
// （EpochID == ""）、无已封存或待保副本，且没有已打开 Store 处于待恢复或恢复失败状态时，
// 仅放行启动时无法打开的初始建库失败记录。
func (app *application) checkDeviceSealingAdmission(ctx context.Context, udid string, allowRecover bool, allowUnavailableWithoutEpoch bool) error {
	return app.checkDeviceSealingAdmissionWithMode(ctx, udid, allowRecover, allowUnavailableWithoutEpoch, false)
}

func (app *application) checkDeviceSealingAdmissionNonBlocking(ctx context.Context, udid string, allowRecover bool, allowUnavailableWithoutEpoch bool) error {
	return app.checkDeviceSealingAdmissionWithMode(ctx, udid, allowRecover, allowUnavailableWithoutEpoch, true)
}

func (app *application) checkDeviceSealingAdmissionWithMode(ctx context.Context, udid string, allowRecover bool, allowUnavailableWithoutEpoch bool, nonBlocking bool) error {
	// 优先读取纯内存封存快照，避免整理持 opMu 期间所有写接口挂起数小时。
	if app.sealingController().hasPendingOrActive(udid) {
		return newHistoryAdmissionError(i18n.HistoryPendingWork, errHistoryPendingWork)
	}
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return nil
	}
	scan, err := m.scanSealingWorkWithMode(ctx, udid, allowRecover, nonBlocking)
	if err != nil {
		return newHistoryAdmissionError(i18n.HistoryUnavailable, err)
	}
	if len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 || len(scan.PendingDiscard) > 0 {
		if totalUnavailable := len(scan.StartupUnavailable) + len(scan.OpenStoreErrors); totalUnavailable > 0 {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_store_unavailable_with_sealing count=%d", totalUnavailable))
		}
		return newHistoryAdmissionError(i18n.HistoryPendingWork, errHistoryPendingWork)
	}
	if allowUnavailableWithoutEpoch && scan.EpochID == "" && len(scan.RecoverableUncertain) == 0 && len(scan.OpenStoreErrors) == 0 {
		return nil
	}
	// 按原因聚合而非按随机 Store ID 截断：真实存储不可用优先于活跃读租约阻塞，确保多库响应确定。
	if startupErr := firstSortedError(scan.StartupUnavailable); startupErr != nil {
		return newHistoryAdmissionError(i18n.HistoryUnavailable, startupErr)
	}
	if len(scan.OpenStoreErrors) > 0 {
		ids := make([]string, 0, len(scan.OpenStoreErrors))
		for id := range scan.OpenStoreErrors {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var firstBusy error
		for _, id := range ids {
			openErr := scan.OpenStoreErrors[id]
			if !errors.Is(openErr, backupstore.ErrBusy) {
				return newHistoryAdmissionError(i18n.HistoryUnavailable, openErr)
			}
			if firstBusy == nil {
				firstBusy = openErr
			}
		}
		if !allowRecover && len(scan.RecoverableUncertain) > 0 {
			return newHistoryAdmissionError(i18n.HistoryUnavailable, backupstore.ErrUncertain)
		}
		return newHistoryAdmissionError(i18n.Busy, firstBusy)
	}
	if !allowRecover && len(scan.RecoverableUncertain) > 0 {
		return newHistoryAdmissionError(i18n.HistoryUnavailable, backupstore.ErrUncertain)
	}
	return nil
}

// schedulerSealingReady 供自动调度在配对探测前检查：
// 已确认封存副本或启动不可用库直接静默跳过；仅对已打开的 ErrUncertain 库做一次独占在线恢复。
func (app *application) schedulerSealingReady(udid string) bool {
	// 内存快照显示该设备正处于排队、整理中、暂停、失败或可疑态时，直接静默跳过，不碰 Store.opMu。
	if app.sealingController().hasPendingOrActive(udid) {
		return false
	}
	app.mu.RLock()
	m := app.backupStorage
	cfg := cloneBackupConfig(app.configs[udid])
	sealingBusy := app.sealingInProgress[udid]
	app.mu.RUnlock()
	if sealingBusy {
		return false
	}
	if m == nil {
		return true
	}
	allowUnavailableWithoutEpoch := cfg != nil && !cfg.History.Enabled
	scan, err := m.scanSealingWork(app.rootCtx, udid, false)
	if err != nil || len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 || len(scan.PendingDiscard) > 0 || len(scan.OpenStoreErrors) > 0 {
		return false
	}
	if allowUnavailableWithoutEpoch && scan.EpochID == "" && len(scan.RecoverableUncertain) == 0 {
		return true
	}
	if len(scan.StartupUnavailable) > 0 {
		return false
	}
	if len(scan.RecoverableUncertain) == 0 {
		return true
	}
	app.mu.Lock()
	if app.deviceRemovalBlockedUnsafe(udid) != nil || app.backupInProgress[udid] || app.sealingInProgress[udid] {
		app.mu.Unlock()
		return false
	}
	app.backupInProgress[udid] = true
	app.mu.Unlock()
	defer func() {
		app.mu.Lock()
		delete(app.backupInProgress, udid)
		app.mu.Unlock()
		app.warmController().wakeIfPending()
	}()
	recCtx := app.rootCtx
	if recCtx == nil {
		recCtx = context.Background()
	}
	releaseWarm, wErr := app.warmController().blockAndPreempt(recCtx, udid)
	if wErr != nil {
		return false
	}
	defer releaseWarm()
	scan, err = m.scanSealingWork(recCtx, udid, true)
	if err != nil || len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 || len(scan.PendingDiscard) > 0 || len(scan.OpenStoreErrors) > 0 {
		return false
	}
	if allowUnavailableWithoutEpoch && scan.EpochID == "" {
		return true
	}
	return len(scan.StartupUnavailable) == 0
}

func (app *application) stageBackupHistorySealing(job *backupJob, run *backupHistoryRun, at time.Time, confirmedSuccess bool) error {
	if run == nil || !run.active {
		return nil
	}
	reason := backupstore.SealingReasonTransferUnconfirmed
	if confirmedSuccess {
		reason = backupstore.SealingReasonTransferConfirmed
	}
	preliminaryCheck := backupCheckResult{
		Kind:        "quick",
		State:       "unavailable",
		Reason:      reason,
		StartedAt:   at,
		CompletedAt: at,
	}
	point := app.historyPoint(run.state, run.generation, at, preliminaryCheck)
	err := run.store.StageSealing(run.work.ID, point)
	if errors.Is(err, backupstore.ErrUncertain) {
		recCtx := app.rootCtx
		if recCtx == nil {
			recCtx = context.Background()
		}
		if _, recErr := run.store.Recover(recCtx); recErr == nil {
			err = run.store.StageSealing(run.work.ID, point)
		}
	}
	if err != nil {
		app.mu.RLock()
		m := app.backupStorage
		app.mu.RUnlock()
		if m != nil {
			// StageSealing 落盘失败时在当前进程内存中登记保护记录，防止同进程在线恢复或回收误删。
			m.markPreservedWorkRecord(preservedWorkRecord{
				UDID:              job.udid,
				StoreID:           run.state.StoreID,
				WorkID:            run.work.ID,
				Point:             point,
				TransferConfirmed: confirmedSuccess,
			})
		}
		code := historyPolicyErrorCode(err, i18n.HistoryUnavailable)
		c := app.sealingController()
		c.mu.Lock()
		st := c.deviceUnsafe(job.udid)
		st.failedWork[run.work.ID] = code
		st.op = historySealingOperation{
			StoreID:      run.state.StoreID,
			WorkID:       run.work.ID,
			EpochID:      run.state.EpochID,
			State:        sealingStateFailed,
			PendingCount: max(1, st.op.PendingCount),
			ErrorCode:    code,
			CanRetry:     true,
			CanDiscard:   true,
			UpdatedAt:    app.sealingUpdatedAt(),
		}
		c.mu.Unlock()
		app.broadcastStatus()

		state := "failed"
		if errors.Is(err, backupstore.ErrUncertain) {
			state = "uncertain"
		}
		app.setHistoryJobState(job, state)
		app.addErrorLog(job.udid, fmt.Sprintf("event=backup.history_sealing_stage_failed job_id=%s error=%v", job.id, err))
		return err
	}
	if !confirmedSuccess {
		// OutputDamaged 已成功落盘为 transfer_unconfirmed sealing，登记入内存快照并唤醒后台以 pending 自动归档。
		c := app.sealingController()
		c.mu.Lock()
		st := c.deviceUnsafe(job.udid)
		st.op = historySealingOperation{
			StoreID:      run.state.StoreID,
			WorkID:       run.work.ID,
			EpochID:      run.state.EpochID,
			State:        sealingStateQueued,
			Phase:        "preparing",
			PendingCount: max(1, st.op.PendingCount),
			CanPause:     true,
			UpdatedAt:    app.sealingUpdatedAt(),
		}
		c.mu.Unlock()
		app.broadcastStatus()
		c.wake()
	}
	return nil
}

// 只在设备写入互斥内，或启动时执行。事务恢复必须先完成。
func (m *backupStorage) reclaimHistoryWork(ctx context.Context, udid string) error {
	st, err := m.deviceState(udid)
	if err != nil || st.EpochID == "" {
		return err
	}
	stores, err := m.deviceStores(udid)
	if err != nil {
		return err
	}
	if st.MigrationDone && (st.Phase == "active" || st.Phase == "enabling") && st.WritableID != "" {
		if st.RetiredWork != "" {
			return backupstore.ErrUncertain
		}
		st.RetiredStore, st.RetiredWork = st.WritableStore, st.WritableID
		st.WritableStore, st.WritableID = "", ""
		st.WritableGeneration, st.WritableCompletedAt = backupstore.Generation{}, time.Time{}
		// 已提交导入点的登记与释放旧引用先落盘，之后才允许删除源。
		if err = m.saveDevice(udid, st); err != nil {
			return err
		}
	}
	if st.RetiredWork != "" {
		if st.RetiredStore == st.WritableStore && st.RetiredWork == st.WritableID {
			return backupstore.ErrUncertain
		}
		s, err := m.store(st.RetiredStore)
		if err != nil {
			return err
		}
		if err = s.AbortWork(ctx, st.RetiredWork); err != nil {
			return err
		}
		st.RetiredStore, st.RetiredWork = "", ""
		if err = m.saveDevice(udid, st); err != nil {
			return err
		}
	}
	for _, s := range stores {
		catalog, err := s.ReadSnapshot()
		if err != nil {
			return err
		}
		ids, err := s.UncommittedWork()
		if err != nil {
			return err
		}
		for _, id := range ids {
			if (catalog.StoreID == st.WritableStore && id == st.WritableID) || m.isPreservedWork(catalog.StoreID, id) || m.isProtectedWarmWork(udid, st, catalog.StoreID, id) {
				continue
			}
			if err = s.AbortWork(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

type historyWorkWriterKey struct{}

// 把工作目录锁交给外部写工具。父进程异常退出也不能让恢复清理越过子进程。
func (app *application) historyWorkWriterContext(ctx context.Context, udid, directory string) (context.Context, func(), error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return ctx, func() {}, nil
	}
	m.mu.Lock()
	locations := append([]historyLocation(nil), m.locations.Stores...)
	m.mu.Unlock()
	for _, loc := range locations {
		if loc.UDID != udid || filepath.Dir(directory) != filepath.Join(loc.Path, "work") {
			continue
		}
		s, err := m.store(loc.ID)
		if err != nil {
			return ctx, nil, err
		}
		writer, err := s.HoldWorkWriter(filepath.Base(directory))
		if err != nil {
			return ctx, nil, err
		}
		return context.WithValue(ctx, historyWorkWriterKey{}, writer), func() { _ = writer.Close() }, nil
	}
	return ctx, func() {}, nil
}

func historyWorkWriter(ctx context.Context) *os.File {
	writer, _ := ctx.Value(historyWorkWriterKey{}).(*os.File)
	return writer
}
