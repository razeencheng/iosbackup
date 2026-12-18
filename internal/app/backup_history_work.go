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

type sealingWorkScan struct {
	EpochID              string
	Sealing              []backupstore.Point
	PreservedWork        []string
	RecoverableUncertain []string
	StartupUnavailable   map[string]error
	OpenStoreErrors      map[string]error
}

// scanSealingWork 在释放 backupStorage.mu 后扫描该设备全部已登记 Store，
// 遵守锁顺序（禁止 backupStorage.mu → Store.*），并区分启动未打开库与已打开库的运行时故障。
func (m *backupStorage) scanSealingWork(ctx context.Context, udid string, allowRecover bool) (sealingWorkScan, error) {
	type target struct {
		id            string
		store         *backupstore.Store
		unavailable   error
		recoverFailed bool
		preservedIDs  []string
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
		var preserved []string
		for workID := range m.preservedWork[location.ID] {
			preserved = append(preserved, workID)
		}
		sort.Strings(preserved)
		targets = append(targets, target{
			id:            location.ID,
			store:         m.stores[location.ID],
			unavailable:   m.unavailable[location.ID],
			recoverFailed: m.recoverFailed[location.ID],
			preservedIDs:  preserved,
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
			scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
			continue
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				recordOpenError(t.id, err)
				scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
				continue
			}
		}
		points, err := t.store.SealingWork()
		if errors.Is(err, backupstore.ErrUncertain) {
			if !allowRecover {
				scan.RecoverableUncertain = append(scan.RecoverableUncertain, t.id)
				scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
				continue
			}
			recCtx := ctx
			if recCtx == nil {
				recCtx = context.Background()
			}
			if _, recErr := t.store.Recover(recCtx); recErr != nil {
				recordOpenError(t.id, recErr)
				scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
				continue
			}
			points, err = t.store.SealingWork()
		}
		if err != nil {
			recordOpenError(t.id, err)
			scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
			continue
		}
		scan.Sealing = append(scan.Sealing, points...)
		if len(t.preservedIDs) > 0 {
			uncommitted, uErr := t.store.UncommittedWork()
			if uErr != nil {
				recordOpenError(t.id, uErr)
				scan.PreservedWork = append(scan.PreservedWork, t.preservedIDs...)
				continue
			}
			present := make(map[string]struct{}, len(uncommitted))
			for _, id := range uncommitted {
				present[id] = struct{}{}
			}
			for _, id := range t.preservedIDs {
				if _, ok := present[id]; ok {
					scan.PreservedWork = append(scan.PreservedWork, id)
				}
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
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return nil
	}
	scan, err := m.scanSealingWork(ctx, udid, allowRecover)
	if err != nil {
		return newHistoryAdmissionError(i18n.HistoryUnavailable, err)
	}
	if len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 {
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
	app.mu.RLock()
	m := app.backupStorage
	cfg := cloneBackupConfig(app.configs[udid])
	app.mu.RUnlock()
	if m == nil {
		return true
	}
	allowUnavailableWithoutEpoch := cfg != nil && !cfg.History.Enabled
	scan, err := m.scanSealingWork(app.rootCtx, udid, false)
	if err != nil || len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 || len(scan.OpenStoreErrors) > 0 {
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
	if app.deviceRemovalBlockedUnsafe(udid) != nil || app.backupInProgress[udid] {
		app.mu.Unlock()
		return false
	}
	app.backupInProgress[udid] = true
	app.mu.Unlock()
	defer func() {
		app.mu.Lock()
		delete(app.backupInProgress, udid)
		app.mu.Unlock()
	}()
	scan, err = m.scanSealingWork(app.rootCtx, udid, true)
	if err != nil || len(scan.Sealing) > 0 || len(scan.PreservedWork) > 0 || len(scan.OpenStoreErrors) > 0 {
		return false
	}
	if allowUnavailableWithoutEpoch && scan.EpochID == "" {
		return true
	}
	return len(scan.StartupUnavailable) == 0
}

func (app *application) stageBackupHistorySealing(job *backupJob, run *backupHistoryRun, at time.Time) error {
	if run == nil || !run.active {
		return nil
	}
	preliminaryCheck := backupCheckResult{
		Kind:        "quick",
		State:       "unavailable",
		Reason:      "commit_pending",
		StartedAt:   at,
		CompletedAt: at,
	}
	point := app.historyPoint(run.state, run.generation, at, preliminaryCheck)
	if err := run.store.StageSealing(run.work.ID, point); err != nil {
		app.mu.RLock()
		m := app.backupStorage
		app.mu.RUnlock()
		if m != nil {
			// StageSealing 在首次落盘失败（例如 ENOSPC 或瞬时 I/O）时，在进程内继续保护该 work，
			// 防止同进程后续在线恢复或重试误将其当作未完成工作目录回收。
			m.markPreservedWork(run.state.StoreID, run.work.ID)
		}
		state := "failed"
		if errors.Is(err, backupstore.ErrUncertain) {
			state = "uncertain"
		}
		app.setHistoryJobState(job, state)
		app.addErrorLog(job.udid, fmt.Sprintf("event=backup.history_sealing_stage_failed job_id=%s error=%v", job.id, err))
		return err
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
			if (catalog.StoreID == st.WritableStore && id == st.WritableID) || m.isPreservedWork(catalog.StoreID, id) {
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
