package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
)

const historyIOTimeout = 6 * time.Hour

var errHistoryImport = errors.New("importing existing backup")

type historyDeviceState struct {
	PointDeletion       *historyPointDeletion  `json:"point_deletion,omitempty"`
	RetiredStore        string                 `json:"retired_store,omitempty"`
	RetiredWork         string                 `json:"retired_work,omitempty"`
	WritableCompletedAt time.Time              `json:"writable_completed_at,omitempty"`
	CurrentReset        bool                   `json:"current_reset,omitempty"`
	DeletedAt           time.Time              `json:"deleted_at,omitempty"`
	TransitionSource    string                 `json:"transition_source,omitempty"`
	CurrentDeleted      bool                   `json:"current_deleted,omitempty"`
	EpochID             string                 `json:"epoch_id"`
	Phase               string                 `json:"phase"` // enabling | active | disabling | disabled
	Count               int                    `json:"count"`
	Root                string                 `json:"root"`
	StoreID             string                 `json:"store_id"`
	LatestStore         string                 `json:"latest_store,omitempty"`
	LatestPoint         string                 `json:"latest_point,omitempty"`
	WritableStore       string                 `json:"writable_store,omitempty"`
	WritableID          string                 `json:"writable_id,omitempty"`
	WritableGeneration  backupstore.Generation `json:"writable_generation,omitempty"`
	MigrationDone       bool                   `json:"migration_done"`
	LegacyState         string                 `json:"legacy_state,omitempty"`
	LegacyBytes         int64                  `json:"legacy_bytes,omitempty"`
}
type backupHistoryRun struct {
	forceFull  bool
	state      historyDeviceState
	store      *backupstore.Store
	work       backupstore.Work
	generation backupstore.Generation
	active     bool
}

func (m *backupStorage) deviceState(udid string) (historyDeviceState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain {
		return historyDeviceState{}, backupstore.ErrUncertain
	}
	return m.locations.Devices[udid], nil
}
func (m *backupStorage) saveDevice(udid string, state historyDeviceState) error {
	if !isEmptyGeneration(state.WritableGeneration) && state.WritableGeneration.Validate() != nil {
		return backupstore.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain {
		return backupstore.ErrUncertain
	}
	if m.locations.Devices == nil {
		m.locations.Devices = map[string]historyDeviceState{}
	}
	m.locations.Devices[udid] = state
	if err := m.save(); err != nil {
		m.uncertain = true
		return errors.Join(backupstore.ErrUncertain, err)
	}
	return nil
}
func (m *backupStorage) store(id string) (*backupstore.Store, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain {
		return nil, backupstore.ErrUncertain
	}
	if err := m.unavailable[id]; err != nil {
		return nil, err
	}
	if s := m.stores[id]; s != nil {
		return s, nil
	}
	return nil, backupstore.ErrUncertain
}
func (m *backupStorage) deviceStores(udid string) ([]*backupstore.Store, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain {
		return nil, backupstore.ErrUncertain
	}
	var stores []*backupstore.Store
	for _, location := range m.locations.Stores {
		if location.UDID == udid {
			if err := m.unavailable[location.ID]; err != nil {
				return nil, err
			}
			s := m.stores[location.ID]
			if s == nil {
				return nil, backupstore.ErrUncertain
			}
			stores = append(stores, s)
		}
	}
	return stores, nil
}

// 调用方必须独占设备写入；读租约由 Recover 再次检查，不能越过仍在使用的来源。
func (m *backupStorage) recoverDevice(ctx context.Context, udid string) error {
	stores, err := m.deviceStores(udid)
	if err != nil {
		return err
	}
	for _, store := range stores {
		if _, err := store.ReadSnapshot(); errors.Is(err, backupstore.ErrUncertain) {
			if _, err = store.Recover(ctx); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

// sourceRoot is a memory-only lookup. The actual reader still validates identity.
func (m *backupStorage) sourceRoot(udid, root string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.locations.Devices[udid]
	if !ok || filepath.Clean(root) != st.Root {
		return root, nil
	}
	if m.uncertain {
		return "", backupstore.ErrUncertain
	}
	id, object, dir := st.LatestStore, st.LatestPoint, "objects"
	if st.Phase == "disabled" {
		id, object, dir = st.WritableStore, st.WritableID, "work"
	}
	if st.CurrentDeleted {
		return "", os.ErrNotExist
	}
	if st.Phase == "enabling" || st.Phase == "disabling" {
		return "", backupstore.ErrBusy
	}
	if id == "" || object == "" {
		return "", os.ErrNotExist
	}
	if err := m.unavailable[id]; err != nil {
		return "", err
	}
	for _, location := range m.locations.Stores {
		if location.ID == id && location.UDID == udid {
			return filepath.Join(location.Path, dir, object), nil
		}
	}
	return "", backupstore.ErrUncertain
}
func (app *application) historySourceRoot(udid, root string) (string, error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return root, nil
	}
	return m.sourceRoot(udid, filepath.Clean(root))
}

// Called only while the common device admission and index writer are held.
func (app *application) prepareBackupHistory(job *backupJob, root string) (*backupHistoryRun, error) {
	releaseWarm, err := app.warmController().blockAndPreempt(job.ctx, job.udid)
	if err != nil {
		return nil, err
	}
	defer releaseWarm()
	if err := app.checkDeviceSealingAdmission(job.ctx, job.udid, true, !job.config.History.Enabled); err != nil {
		return nil, err
	}
	if job.config.HistoryPolicyPending && !job.historyPolicyOnly {
		// 重启或迁移中断后先完成已保存的目标策略，不能按旧来源模式开始写手机数据。
		// 仅拷贝不可变任务上下文，避免与 app.mu 保护的 stopAccepted 等字段产生数据竞争。
		transition := backupJob{
			id:                job.id,
			udid:              job.udid,
			automatic:         job.automatic,
			ctx:               job.ctx,
			config:            job.config,
			request:           job.request,
			historyPolicyOnly: true,
		}
		if _, err := app.prepareBackupHistory(&transition, root); err != nil {
			return nil, err
		}
		if err := app.completeHistoryPolicy(&transition); err != nil {
			return nil, err
		}
		job.config.HistoryPolicyPending = false
	}
	policy, err := job.config.History.Normalize()
	if err != nil {
		return nil, err
	}
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		if policy.Enabled {
			return nil, backupstore.ErrUncertain
		}
		return nil, nil
	}
	st, err := m.deviceState(job.udid)
	if err != nil {
		return nil, err
	}
	// 从未建立过历史纪元时关闭历史可直接退回原地备份，不受此前未成功的初始化登记阻塞。
	if !policy.Enabled && st.EpochID == "" {
		return nil, nil
	}
	if err := m.recoverDevice(job.ctx, job.udid); err != nil {
		return nil, err
	}
	st, err = m.reconcileHistoryLatest(job.udid)
	if err != nil {
		app.warmController().setReclaimBlocked(job.udid, true)
		return nil, err
	}
	if err = app.checkDeviceSealingAdmission(job.ctx, job.udid, false, false); err != nil {
		return nil, err
	}
	if err = m.reclaimHistoryWork(job.ctx, job.udid); err != nil {
		app.warmController().setReclaimBlocked(job.udid, true)
		return nil, err
	}
	app.warmController().setReclaimBlocked(job.udid, false)
	st, err = m.deviceState(job.udid)
	if err != nil {
		return nil, err
	}
	if !job.historyPolicyOnly {
		app.setHistoryJobState(job, "preparing")
	}
	app.reportHistoryPreparation(job, backupstore.CopyReport{Phase: "waiting"})
	ctx, cancel := context.WithTimeout(job.ctx, historyIOTimeout)
	defer cancel()
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root = filepath.Clean(root)
	if !safeBackupRoot(root) {
		return nil, backupstore.ErrUnsafe
	}
	// 所有后续路径（含稳态封存 saveDevice 与关闭历史后的当前写入状态更新）都会写入配置卷；
	// 先校验配置卷最低事务余量并在不足时驱逐可丢弃热副本，避免后续 saveDevice 遭遇 ENOSPC 将全局存储标为 ErrUncertain。
	keepWarmForConfig := job.udid
	if !policy.Enabled || job.request.Mode == "full" || st.Phase != "active" || st.Root != root {
		keepWarmForConfig = ""
	}
	if !app.ensureWritableHeadroomBeforePersist(ctx, keepWarmForConfig, true, app.paths.ConfigsRoot) {
		return nil, backupstore.ErrCapacity
	}
	if !policy.Enabled {
		if st.Phase != "disabled" || st.Root != root {
			st, err = app.disableBackupHistory(ctx, job, root, st)
			if err != nil {
				return nil, err
			}
		}
		store, err := m.store(st.WritableStore)
		if err != nil {
			return nil, err
		}
		if st.CurrentDeleted && !st.CurrentReset {
			if err = store.AbortWork(ctx, st.WritableID); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
			if err != nil {
				return nil, err
			}
			if !app.ensureWritableHeadroomBeforePersist(ctx, "", true, root, app.paths.ConfigsRoot) {
				releaseAllWarm()
				return nil, backupstore.ErrCapacity
			}
			work, _, err := m.prepareFrom(ctx, st.StoreID, job.id, "", "", app.historyCopyOptions(job))
			releaseAllWarm()
			if err != nil {
				return nil, err
			}
			if err = store.SyncWork(ctx, work.ID); err != nil {
				return nil, err
			}
			st.WritableID = work.ID
			st.WritableStore = st.StoreID
			st.CurrentReset = true
			st.WritableGeneration = backupstore.Generation{}
			st.WritableCompletedAt = time.Time{}
			if err = m.saveDevice(job.udid, st); err != nil {
				return nil, err
			}
		}
		work, err := store.WorkLocation(st.WritableID)
		if err != nil {
			return nil, err
		}
		return &backupHistoryRun{state: st, store: store, work: work, forceFull: st.CurrentDeleted}, nil
	}
	if st.Phase != "disabled" && st.EpochID != "" && policy.Count < st.Count && !job.config.HistoryPolicyPending {
		return nil, backupstore.ErrConflict
	}
	if st.Phase == "disabling" {
		st, err = app.disableBackupHistory(ctx, job, root, st)
		if err != nil {
			return nil, err
		}
	}
	// 稳态活跃设备在规范化目标路径、保留数和迁移状态均未变化时无需在容量核查/GC 之前重复写盘 history-stores.json；
	// 必须按 EvalSymlinks 解析后的规范路径核对已登记 Store，避免根目录符号链接切换后静默写回旧库。
	needsCreate := !m.matchesStoreRoot(st.StoreID, job.udid, root)
	needsPersist := needsCreate || st.EpochID == "" || st.Phase != "active" || !st.MigrationDone || st.Root != root || st.Count != policy.Count
	if needsPersist {
		keepUDID := job.udid
		if job.request.Mode == "full" || st.Phase != "active" || st.Root != root || needsCreate {
			keepUDID = ""
		}
		if !app.ensureWritableHeadroomBeforePersist(ctx, keepUDID, true, root, app.paths.ConfigsRoot) {
			return nil, backupstore.ErrCapacity
		}
	}
	id := st.StoreID
	if needsCreate {
		id, err = m.create(ctx, root, job.udid)
		if err != nil {
			return nil, err
		}
	}
	if st.EpochID == "" || st.Phase == "disabled" {
		st.EpochID, err = backupstore.NewID()
		if err != nil {
			return nil, err
		}
		st.Phase = "enabling"
		if st.CurrentDeleted {
			st.LatestStore, st.LatestPoint = "", ""
		}
		st.MigrationDone = false
	}
	if needsPersist {
		st.StoreID, st.Root, st.Count = id, root, policy.Count
		if err = m.saveDevice(job.udid, st); err != nil {
			return nil, err
		}
	}
	gen, err := app.generationRegistry().historyGeneration(job.udid, "")
	if err != nil {
		return nil, err
	}
	if !st.MigrationDone {
		st, err = app.migrateHistorySource(ctx, job, st, gen)
		if err != nil {
			return nil, operationError(historyPolicyErrorCode(err, i18n.HistoryImportFailed), fmt.Errorf("%w: %w", errHistoryImport, err), "")
		}
	}
	if st.Phase != "active" {
		st.Phase = "active"
		if err = m.saveDevice(job.udid, st); err != nil {
			return nil, err
		}
	}
	gen, err = app.generationRegistry().historyGeneration(job.udid, "")
	if err != nil {
		return nil, err
	}
	store, err := m.store(id)
	if err != nil {
		return nil, err
	}
	if job.historyPolicyOnly {
		// 策略调整可能更新了目录/存储根；提前返回前核对并清理不再匹配的旧热副本。
		if entry, ok := app.warmController().peekReady(job.udid); ok {
			if entry.StoreID != st.StoreID ||
				entry.BaselineStore != st.LatestStore ||
				entry.BaselinePoint != st.LatestPoint ||
				!sameBackupGeneration(entry.Generation, gen) ||
				entry.Root != st.Root {
				if popped, had := app.warmController().popReady(job.udid); had {
					app.abortWarmEntry(ctx, popped)
				}
			}
		}
		job.historyCleanup = "running"
		deferred, err := app.collectBackupHistoryResult(ctx, job.udid, st, gen)
		if err != nil {
			job.historyCleanup = "failed"
			return nil, err
		}
		job.historyCleanup = "completed"
		if deferred {
			job.historyCleanup = "deferred"
		}
		return &backupHistoryRun{state: st, store: store, generation: gen, active: true}, nil
	}
	// 先按快照读取最新点体积与热副本状态用于空间水位评估，并在最终选定基线之前执行紧急 GC，
	// 保持“先 GC、后选基线”顺序，杜绝已选基线在未持租约窗口内被同步 GC 删掉导致 ErrInvalid。
	var baselineHint backupstore.Point
	warmReady := false
	if !st.CurrentDeleted && job.request.Mode != "full" && st.LatestPoint != "" {
		if srcStore, sErr := m.store(st.LatestStore); sErr == nil {
			if snap, cErr := srcStore.Snapshot(); cErr == nil {
				if pt, ok := snap.Points[st.LatestPoint]; ok {
					baselineHint = pt
				}
			}
		}
		if entry, ok := app.warmController().peekReady(job.udid); ok &&
			entry.StoreID == id &&
			entry.BaselineStore == st.LatestStore &&
			entry.BaselinePoint == st.LatestPoint &&
			sameBackupGeneration(entry.Generation, gen) &&
			entry.Root == root {
			warmReady = true
		}
	}
	// 仅当存在待删点且对应库所在卷剩余空间/inode 低于安全水位时才在备前同步 GC；
	// 空间充足时交由封存发布后的后台 collectBackupHistory 统一清理，避免阻塞弹窗。
	gcDeferred, err := app.collectBackupHistoryIfUrgent(ctx, job.udid, st, gen, baselineHint, warmReady)
	if err != nil {
		return nil, err
	}
	baseline, sourceStore, err := app.selectHistoryBaseline(ctx, m, job.udid, st, gen, job.request.Mode)
	if err != nil {
		return nil, err
	}
	if baseline != "" && job.request.Mode != "full" {
		if _, hasWarm := app.warmController().peekReady(job.udid); hasWarm {
			if err := app.ensureWarmClaimCapacity(ctx, m, job.udid, id, st, gen, gcDeferred); err != nil {
				return nil, err
			}
			if work, _, hit := app.claimWarmWork(ctx, m, job, id, sourceStore, baseline, gen, root); hit {
				return &backupHistoryRun{state: st, store: store, work: work, generation: gen, active: true}, nil
			}
		}
	} else if entry, ok := app.warmController().popReady(job.udid); ok {
		app.abortWarmEntry(ctx, entry)
	}
	releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
	if err != nil {
		return nil, err
	}
	defer releaseAllWarm()
	firstOpts, emitDeferredFailed := app.historyCopyOptionsForAttempt(job, true)
	work, _, err := prepareBackupHistoryFrom(m, ctx, id, job.id, sourceStore, baseline, firstOpts)
	if err != nil && isHistoryCapacityError(err) && !errors.Is(err, backupstore.ErrUncertain) {
		evicted := app.evictReadyWarmWorkdirs(ctx)
		if gcDeferred || warmReady || evicted > 0 {
			app.addWarnLog(job.udid, fmt.Sprintf("event=backup.history_prepare_capacity_retry evicted_warm=%d error=%v", evicted, err))
			app.reportHistoryPreparationWithMeta(job, backupstore.CopyReport{Phase: "waiting"}, "cold", nil)
			if gcDeferred || warmReady {
				if gcErr := app.collectBackupHistory(ctx, job.udid, st, gen); gcErr != nil {
					emitDeferredFailed()
					return nil, gcErr
				}
			}
			baseline, sourceStore, err = app.selectHistoryBaseline(ctx, m, job.udid, st, gen, job.request.Mode)
			if err != nil {
				emitDeferredFailed()
				return nil, err
			}
			work, _, err = prepareBackupHistoryFrom(m, ctx, id, job.id, sourceStore, baseline, app.historyCopyOptions(job))
		} else {
			emitDeferredFailed()
		}
	} else if err != nil {
		emitDeferredFailed()
	}
	if err != nil {
		return nil, err
	}
	return &backupHistoryRun{state: st, store: store, work: work, generation: gen, active: true, forceFull: baseline == ""}, nil
}

const (
	transactionMinFreeBytes  uint64 = 16 << 20
	transactionMinFreeInodes uint64 = 33
)

// ensureWritableHeadroomBeforePersist 在执行持久化事务写入（saveDevice / NewWork / Freeze / GC）前，
// 仅按实际事务最低可写余量（16 MiB / 33 inodes，与 GC 延后和预热门槛 IOSBK_MIN_FREE_BYTES 分离）检查目标卷，
// 不足时优先驱逐可丢弃的热工作副本，防止满盘写入将存储标为 ErrUncertain，同时不阻断低空间下缩减保留或恢复。
func (app *application) ensureWritableHeadroomBeforePersist(ctx context.Context, keepUDID string, evictSelfIfStillLow bool, paths ...string) bool {
	capFn := preBackupStorageCapacity
	if capFn == nil {
		capFn = backupstore.StorageCapacity
	}
	allOK := func() bool {
		for _, p := range paths {
			if p == "" {
				continue
			}
			c, err := capFn(p)
			if err != nil || !c.BytesKnown || c.Bytes < transactionMinFreeBytes || (c.InodesKnown && c.Inodes < transactionMinFreeInodes) {
				return false
			}
		}
		return true
	}
	if allOK() {
		return true
	}
	if evicted := app.evictReadyWarmWorkdirsExcept(ctx, keepUDID); evicted > 0 {
		logTarget := keepUDID
		if logTarget == "" {
			logTarget = "SYSTEM"
		}
		app.addWarnLog(logTarget, fmt.Sprintf("event=backup.history_warm_evicted_before_persist evicted_warm=%d", evicted))
		if allOK() {
			return true
		}
	}
	if evictSelfIfStillLow && keepUDID != "" {
		if entry, had := app.warmController().popReady(keepUDID); had {
			app.addInfoLog(entry.UDID, fmt.Sprintf("event=backup.history_warm_evicted reason=persist_capacity work_id=%s", entry.WorkID))
			app.abortWarmEntry(ctx, entry)
			return allOK()
		}
	}
	return false
}

// ensureWarmClaimCapacity 在热工作副本 O(1) 认领前复核最低可写字节与 inode 事务余量（与冷准备一致的 16 MiB / 33 inodes），
// 防止空间已耗尽或字节余量无法验证时跳过冷准备门禁直接进入手机传输；不足时优先驱逐其他设备热副本并补跑延后 GC。
func (app *application) ensureWarmClaimCapacity(ctx context.Context, m *backupStorage, udid, storeID string, st historyDeviceState, gen backupstore.Generation, gcDeferred bool) error {
	storePath, ok := m.storePath(storeID)
	if !ok {
		return backupstore.ErrUncertain
	}
	capFn := preBackupStorageCapacity
	if capFn == nil {
		capFn = backupstore.StorageCapacity
	}
	sufficient := func() (bool, error) {
		c, err := capFn(storePath)
		if err != nil {
			return false, err
		}
		if !c.BytesKnown || c.Bytes < transactionMinFreeBytes {
			return false, nil
		}
		if c.InodesKnown && c.Inodes < transactionMinFreeInodes {
			return false, nil
		}
		return true, nil
	}
	okCap, err := sufficient()
	if err != nil {
		return err
	}
	if okCap {
		return nil
	}
	evicted := app.evictReadyWarmWorkdirsExcept(ctx, udid)
	if evicted > 0 || gcDeferred {
		app.addWarnLog(udid, fmt.Sprintf("event=backup.history_warm_claim_capacity_retry evicted_warm=%d gc_deferred=%t", evicted, gcDeferred))
		if gcDeferred {
			if gcErr := app.collectBackupHistory(ctx, udid, st, gen); gcErr != nil {
				return gcErr
			}
		}
		okCap, err = sufficient()
		if err != nil {
			return err
		}
		if okCap {
			return nil
		}
	}
	if entry, had := app.warmController().popReady(udid); had {
		app.abortWarmEntry(ctx, entry)
	}
	return backupstore.ErrCapacity
}

func (app *application) selectHistoryBaseline(ctx context.Context, m *backupStorage, udid string, st historyDeviceState, gen backupstore.Generation, mode string) (string, string, error) {
	if st.CurrentDeleted || mode == "full" || st.LatestPoint == "" {
		return "", "", nil
	}
	source, err := m.store(st.LatestStore)
	if err != nil {
		return "", "", err
	}
	catalog, err := source.Snapshot()
	if err != nil {
		return "", "", err
	}
	point, ok := catalog.Points[st.LatestPoint]
	if ok && sameBackupGeneration(point.Generation, gen) && point.State == "normal" && gen.Kind != "unknown" {
		state, err := app.generationRegistry().load(udid)
		if err != nil {
			return "", "", err
		}
		if state.compatibleBaseline(point, true) && app.plistLimit().historyBaselineMetadata(ctx, source, point, gen) {
			return point.ID, point.StoreID, nil
		}
	}
	return "", "", nil
}

func isHistoryCapacityError(err error) bool {
	return errors.Is(err, backupstore.ErrCapacity) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

var prepareBackupHistoryFrom = func(m *backupStorage, ctx context.Context, id, job, sourceID, baseline string, options backupstore.CopyOptions) (backupstore.Work, backupstore.CopyReport, error) {
	return m.prepareFrom(ctx, id, job, sourceID, baseline, options)
}

func (limit plistReadLimit) historyBaselineMetadata(ctx context.Context, store *backupstore.Store, p backupstore.Point, g backupstore.Generation) bool {
	return limit.historyBaselineMetadataWithLease(ctx, store, p, g, false)
}

func (limit plistReadLimit) historyBaselineMetadataWithLease(ctx context.Context, store *backupstore.Store, p backupstore.Point, g backupstore.Generation, preemptible bool) bool {
	if !sameBackupGeneration(p.Generation, g) {
		return false
	}
	var (
		lease *backupstore.Lease
		err   error
	)
	if preemptible {
		lease, err = store.AcquirePreemptible(p.ID)
	} else {
		lease, err = store.Acquire(p.ID)
	}
	if err != nil {
		return false
	}
	defer lease.Close()
	metadata, err := limit.readPlist(ctx, lease.Root, "Manifest.plist", nil)
	if err != nil {
		return false
	}
	encrypted, ok := metadata["IsEncrypted"].(bool)
	if !ok || encrypted != (g.Kind == "encrypted") {
		return false
	}
	if encrypted {
		return p.Generation.KeybagDigest != "" && historyKeybagDigest(metadata) == p.Generation.KeybagDigest
	}
	return true
}

const (
	preBackupGCHeadroomFloor uint64 = 20 << 30
	preBackupGCMinFreeInodes uint64 = 262144
)

var preBackupStorageCapacity = backupstore.StorageCapacity

// collectBackupHistoryIfUrgent 仅在存在待删点且对应库所在卷剩余空间或 inode 低于含传输余量的安全水位时同步 GC。
// 返回 deferred=true 表示存在待删点且因余量充足暂缓到了封存后清理；对动态分配 inode 的卷（如 Linux Btrfs 返回 InodesKnown=false）
// 依据字节余量判断，并在准备阶段遇容量错误时通过单次补 GC 重试兜底。
func (app *application) collectBackupHistoryIfUrgent(ctx context.Context, udid string, st historyDeviceState, gen backupstore.Generation, baseline backupstore.Point, warmReady bool) (bool, error) {
	stores, err := app.backupStorage.deviceStores(udid)
	if err != nil {
		return false, err
	}
	type deletableStore struct {
		storeID string
		path    string
	}
	var targets []deletableStore
	urgent := false
	for _, store := range stores {
		if err = ctx.Err(); err != nil {
			return false, err
		}
		req := backupstore.RetentionRequest{Policy: backupstore.Policy{Enabled: st.Phase == "active", Count: st.Count}, EpochID: st.EpochID, GenerationID: gen.ID, Now: app.nowTime()}
		plan, err := store.PlanGC(req)
		if err != nil {
			return false, err
		}
		if len(plan.Delete) > 0 {
			snap, sErr := store.ReadSnapshot()
			if sErr != nil {
				urgent = true
				break
			}
			path, ok := app.backupStorage.storePath(snap.StoreID)
			if !ok {
				urgent = true
				break
			}
			targets = append(targets, deletableStore{storeID: snap.StoreID, path: path})
		}
	}
	if !urgent && len(targets) == 0 {
		return false, nil
	}
	if !urgent {
		capFn := preBackupStorageCapacity
		if capFn == nil {
			capFn = backupstore.StorageCapacity
		}
		floor := preBackupGCHeadroomFloor
		if app.runtimeConfig.MinFreeBytes > floor {
			floor = app.runtimeConfig.MinFreeBytes
		}
		for _, target := range targets {
			capInfo, capErr := capFn(target.path)
			if capErr != nil || !capInfo.BytesKnown {
				urgent = true
				break
			}
			if capInfo.InodesKnown && capInfo.Inodes < preBackupGCMinFreeInodes {
				urgent = true
				break
			}
			need := floor
			if !warmReady {
				if !baseline.BytesKnown || baseline.Bytes < 0 {
					urgent = true
					break
				}
				baseBytes := uint64(baseline.Bytes)
				if baseBytes > math.MaxUint64/2 {
					need = math.MaxUint64
				} else {
					if twice := baseBytes * 2; twice > need {
						need = twice
					}
					if baseBytes > math.MaxUint64-floor {
						need = math.MaxUint64
					} else if withFloor := baseBytes + floor; withFloor > need {
						need = withFloor
					}
				}
			}
			if capInfo.Bytes < need {
				urgent = true
				break
			}
		}
	}
	if !urgent {
		app.addInfoLog(udid, "event=backup.history_gc_deferred reason=headroom_sufficient")
		return true, nil
	}
	return false, app.collectBackupHistory(ctx, udid, st, gen)
}

func (app *application) collectBackupHistory(ctx context.Context, udid string, st historyDeviceState, gen backupstore.Generation) error {
	_, err := app.collectBackupHistoryResult(ctx, udid, st, gen)
	return err
}

func (app *application) collectBackupHistoryResult(ctx context.Context, udid string, st historyDeviceState, gen backupstore.Generation) (bool, error) {
	deferred := false
	stores, err := app.backupStorage.deviceStores(udid)
	if err != nil {
		return false, err
	}
	for _, store := range stores {
		if err = ctx.Err(); err != nil {
			return deferred, err
		}
		req := backupstore.RetentionRequest{Policy: backupstore.Policy{Enabled: st.Phase == "active", Count: st.Count}, EpochID: st.EpochID, GenerationID: gen.ID, Now: app.nowTime()}
		plan, err := store.PlanGC(req)
		if err != nil {
			return deferred, err
		}
		for _, reason := range plan.Retain {
			deferred = deferred || reason == "in_use"
		}
		if len(plan.Delete) > 0 {
			if snap, sErr := store.ReadSnapshot(); sErr == nil {
				if storePath, ok := app.backupStorage.storePath(snap.StoreID); ok {
					// 同步 GC 需先落盘 recycle-intent 事务；空间已耗尽时先驱逐可丢弃热副本，避免 ENOSPC 将健康库标为 ErrUncertain。
					if !app.ensureWritableHeadroomBeforePersist(ctx, "", true, storePath) {
						return deferred, backupstore.ErrCapacity
					}
				}
			}
			releaseWarm, err := app.warmController().blockAndPreempt(ctx, udid)
			if err != nil {
				return deferred, err
			}
			removed, err := store.GC(ctx, req, plan.Revision)
			releaseWarm()
			if err != nil {
				return deferred, err
			}
			deferred = deferred || len(removed) < len(plan.Delete)
		}
	}
	return deferred, nil
}
func (app *application) disableBackupHistory(ctx context.Context, job *backupJob, root string, st historyDeviceState) (historyDeviceState, error) {
	releaseWarm, err := app.invalidateAndPreemptWarmWork(ctx, job.udid)
	if err != nil {
		return st, err
	}
	defer releaseWarm()
	releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
	if err != nil {
		return st, err
	}
	defer releaseAllWarm()
	m := app.backupStorage
	checkPaths := append([]string{root, app.paths.ConfigsRoot}, m.deviceFreezeStorePaths(job.udid, root)...)
	if !app.ensureWritableHeadroomBeforePersist(ctx, "", true, checkPaths...) {
		return st, backupstore.ErrCapacity
	}
	if st.Phase != "disabling" {
		st.TransitionSource = "normal"
		if st.Phase == "enabling" && !st.MigrationDone && st.LatestPoint == "" && st.WritableID == "" {
			if _, err := os.Lstat(filepath.Join(st.Root, job.udid)); !errors.Is(err, os.ErrNotExist) {
				st.TransitionSource = "legacy"
			}
		}
		if st.Phase == "disabled" && st.WritableID != "" && !st.CurrentDeleted {
			st.TransitionSource = "current"
		}
	}
	previous := st
	st.Phase = "disabling"
	if err := m.saveDevice(job.udid, st); err != nil {
		return st, err
	}
	stores, err := m.deviceStores(job.udid)
	if err != nil {
		return st, err
	}
	for _, s := range stores {
		if err = s.Freeze(ctx); err != nil {
			return st, err
		}
	}
	id, err := m.create(ctx, root, job.udid)
	if err != nil {
		return st, err
	}
	sourceStore, baseline := st.LatestStore, st.LatestPoint
	if st.CurrentDeleted {
		sourceStore, baseline = "", ""
	}
	legacyMissing := false
	if previous.TransitionSource == "legacy" && !legacyMissing {
		_, rootErr := os.Stat(previous.Root)
		_, legacyErr := os.Lstat(filepath.Join(previous.Root, job.udid))
		legacyMissing = rootErr == nil && errors.Is(legacyErr, os.ErrNotExist)
	}
	var work backupstore.Work
	copyWorkWithEvictRetry := func(copyOnce func(suppressFailed bool) (backupstore.Work, error, func())) (backupstore.Work, error) {
		w, copyErr, emitDeferred := copyOnce(true)
		if copyErr != nil && isHistoryCapacityError(copyErr) && !errors.Is(copyErr, backupstore.ErrUncertain) {
			if evicted := app.evictReadyWarmWorkdirs(ctx); evicted > 0 {
				app.addWarnLog(job.udid, fmt.Sprintf("event=backup.history_transition_capacity_retry evicted_warm=%d error=%v", evicted, copyErr))
				w, copyErr, _ = copyOnce(false)
				return w, copyErr
			}
		}
		if copyErr != nil && emitDeferred != nil {
			emitDeferred()
		}
		return w, copyErr
	}
	if previous.TransitionSource == "current" && previous.WritableID != "" && !previous.CurrentDeleted {
		oldStore, e := m.store(previous.WritableStore)
		if e != nil {
			return st, e
		}
		oldWork, e := oldStore.WorkLocation(previous.WritableID)
		if e != nil {
			return st, e
		}
		target, e := m.store(id)
		if e != nil {
			return st, e
		}
		work, err = copyWorkWithEvictRetry(func(suppressFailed bool) (backupstore.Work, error, func()) {
			w, wErr := target.NewWork(job.id)
			if wErr != nil {
				return backupstore.Work{}, wErr, nil
			}
			options, emitDeferred := app.historyCopyOptionsForAttempt(job, suppressFailed)
			select {
			case m.slot <- struct{}{}:
			case <-ctx.Done():
				_ = target.AbortWork(context.Background(), w.ID)
				return backupstore.Work{}, ctx.Err(), emitDeferred
			}
			_, copyErr := backupstore.CopyTree(ctx, oldWork.Directory, w.Directory, options)
			<-m.slot
			if copyErr != nil {
				_ = target.AbortWork(context.Background(), w.ID)
				return backupstore.Work{}, copyErr, emitDeferred
			}
			return w, nil, emitDeferred
		})
		if err != nil {
			return st, err
		}
	} else if previous.TransitionSource == "legacy" && !legacyMissing {
		// 兼容旧版本遗留的首次迁移中断：原目录仍是来源，不能改用空副本。
		target, e := m.store(id)
		if e != nil {
			return st, e
		}
		work, err = copyWorkWithEvictRetry(func(suppressFailed bool) (backupstore.Work, error, func()) {
			w, wErr := target.NewWork(job.id)
			if wErr != nil {
				return backupstore.Work{}, wErr, nil
			}
			options, emitDeferred := app.historyCopyOptionsForAttempt(job, suppressFailed)
			select {
			case m.slot <- struct{}{}:
			case <-ctx.Done():
				_ = target.AbortWork(context.Background(), w.ID)
				return backupstore.Work{}, ctx.Err(), emitDeferred
			}
			_, copyErr := backupstore.CopyTree(ctx, filepath.Join(previous.Root, job.udid), w.Directory, options)
			<-m.slot
			if copyErr != nil {
				_ = target.AbortWork(context.Background(), w.ID)
				return backupstore.Work{}, copyErr, emitDeferred
			}
			return w, nil, emitDeferred
		})
		if err != nil {
			return st, err
		}
	} else {
		work, err = copyWorkWithEvictRetry(func(suppressFailed bool) (backupstore.Work, error, func()) {
			options, emitDeferred := app.historyCopyOptionsForAttempt(job, suppressFailed)
			w, _, prepErr := m.prepareFrom(ctx, id, job.id, sourceStore, baseline, options)
			return w, prepErr, emitDeferred
		})
		if err != nil {
			return st, err
		}
	}
	store, err := m.store(id)
	if err != nil {
		return st, err
	}
	if err = store.SyncWork(ctx, work.ID); err != nil {
		return st, err
	}
	st.Phase, st.Root, st.StoreID = "disabled", root, id
	st.TransitionSource = ""
	st.WritableStore, st.WritableID = id, work.ID
	if previous.WritableID != "" && previous.WritableID != work.ID {
		st.RetiredStore, st.RetiredWork = previous.WritableStore, previous.WritableID
	}
	st.CurrentReset = st.CurrentDeleted
	if previous.TransitionSource == "legacy" && !legacyMissing {
		st.WritableGeneration, err = app.importHistoryGeneration(ctx, job.udid, work.Directory, previous)
		if err != nil {
			return st, err
		}
		st.WritableCompletedAt = app.historyImportCompletion(ctx, work.Directory, previous)
	} else if previous.TransitionSource != "current" && st.LatestPoint != "" {
		source, e := m.store(st.LatestStore)
		if e != nil {
			return st, e
		}
		c, e := source.Snapshot()
		if e != nil {
			return st, e
		}
		st.WritableGeneration = c.Points[st.LatestPoint].Generation
		st.WritableCompletedAt = c.Points[st.LatestPoint].CompletedAt
	}
	if err = m.saveDevice(job.udid, st); err != nil {
		return st, err
	}
	if err = m.reclaimHistoryWork(ctx, job.udid); err != nil {
		return st, err
	}
	return m.deviceState(job.udid)
}
func isDirEmpty(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
	return len(entries) == 0, nil
}

func (app *application) migrateHistorySource(ctx context.Context, job *backupJob, st historyDeviceState, gen backupstore.Generation) (historyDeviceState, error) {
	m := app.backupStorage
	source := filepath.Join(st.Root, job.udid)
	if st.CurrentDeleted {
		st.MigrationDone = true
		st.LegacyState = "deleted"
		return st, m.saveDevice(job.udid, st)
	}
	if st.WritableID != "" {
		s, err := m.store(st.WritableStore)
		if err != nil {
			return st, err
		}
		work, err := s.WorkLocation(st.WritableID)
		if err != nil {
			return st, err
		}
		source = work.Directory
	}
	st.MigrationDone = true
	if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
		st.LegacyState = "missing"
		return st, m.saveDevice(job.udid, st)
	} else if err != nil {
		return st, err
	}
	if st.WritableID != "" {
		// 关闭历史时为从未备份的新设备准备的空工作目录不含任何备份数据，
		// 重新开启历史时跳过迁移，避免生成永久保留的 0 B 异常历史点。
		if empty, emptyErr := isDirEmpty(source); emptyErr == nil && empty {
			st.LegacyState = "missing"
			return st, m.saveDevice(job.udid, st)
		}
	}
	app.reportHistoryPreparation(job, backupstore.CopyReport{Phase: "scanning"})
	result := app.checkBackupSourceAt(ctx, job.udid, filepath.Dir(source), "quick")
	st.LegacyBytes, _ = originalBackupSize(ctx, source)
	store, err := m.store(st.StoreID)
	if err != nil {
		return st, err
	}
	releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
	if err != nil {
		return st, err
	}
	defer releaseAllWarm()
	copyImportOnce := func(suppressFailed bool) (backupstore.Work, error, func()) {
		w, wErr := store.NewWork(job.id)
		if wErr != nil {
			return backupstore.Work{}, wErr, nil
		}
		options, emitDeferred := app.historyCopyOptionsForAttempt(job, suppressFailed)
		select {
		case m.slot <- struct{}{}:
		case <-ctx.Done():
			_ = store.AbortWork(context.Background(), w.ID)
			return backupstore.Work{}, ctx.Err(), emitDeferred
		}
		_, copyErr := backupstore.CopyTree(ctx, source, w.Directory, options)
		<-m.slot
		if copyErr != nil {
			_ = store.AbortWork(context.Background(), w.ID)
			return backupstore.Work{}, copyErr, emitDeferred
		}
		return w, nil, emitDeferred
	}
	work, err, emitDeferred := copyImportOnce(true)
	if err != nil && isHistoryCapacityError(err) && !errors.Is(err, backupstore.ErrUncertain) {
		if evicted := app.evictReadyWarmWorkdirs(ctx); evicted > 0 {
			app.addWarnLog(job.udid, fmt.Sprintf("event=backup.history_import_capacity_retry evicted_warm=%d error=%v", evicted, err))
			work, err, _ = copyImportOnce(false)
		} else if emitDeferred != nil {
			emitDeferred()
		}
	} else if err != nil && emitDeferred != nil {
		emitDeferred()
	}
	if err != nil {
		return st, err
	}
	gen, err = app.importHistoryGeneration(ctx, job.udid, work.Directory, st)
	if err != nil {
		return st, err
	}
	at := app.historyImportCompletion(ctx, work.Directory, st)
	unknownTime := at.IsZero() || at.After(app.nowTime())
	if unknownTime {
		at = app.nowTime()
		result.State = "unavailable"
		if result.PlistFile == "" {
			result.Reason = "unknown_source_time"
		}
	}
	st.LegacyState = result.State
	point := app.historyPoint(st, gen, at, result)
	point.CompletionUnknown = unknownTime
	if st.LegacyState != "passed" {
		point.Manual = true
	}
	saved, err := store.Commit(ctx, work.ID, point)
	if err != nil {
		if errors.Is(err, backupstore.ErrSyncWriteback) {
			// 历史导入源目录未被改写，写回失败的临时副本直接尝试清理；即便清理失败也会因可疑标记禁止发布。
			_ = store.DiscardSealingWork(context.Background(), work.ID)
		}
		return st, err
	}
	if saved.State == "normal" {
		st.LatestStore, st.LatestPoint = saved.StoreID, saved.ID
	}
	if err = m.saveDevice(job.udid, st); err != nil {
		return st, err
	}
	if err = m.reclaimHistoryWork(ctx, job.udid); err != nil {
		return st, err
	}
	return m.deviceState(job.udid)
}
func (app *application) historyPoint(st historyDeviceState, gen backupstore.Generation, at time.Time, check backupCheckResult) backupstore.Point {
	state := "pending"
	if check.State == "passed" {
		state = "normal"
	}
	return backupstore.Point{Generation: gen, EpochID: st.EpochID, CompletedAt: at, Day: at.In(app.deploymentLocation()).Format("2006-01-02"), Timezone: app.deploymentLocation().String(), State: state, Check: historyCheckEvidence(check)}
}
func (app *application) generationForHistoryResult(ctx context.Context, udid, dir string, fallback backupstore.Generation) (backupstore.Generation, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fallback, err
	}
	defer root.Close()
	manifest, err := app.plistLimit().readPlist(ctx, root, "Manifest.plist", nil)
	if err != nil {
		return fallback, err
	}
	encrypted, ok := manifest["IsEncrypted"].(bool)
	if !ok {
		return fallback, backupstore.ErrInvalid
	}
	kind := "unencrypted"
	digest := ""
	if encrypted {
		kind = "encrypted"
		digest = historyKeybagDigest(manifest)
	}
	if encrypted && digest != "" && digest != fallback.KeybagDigest && app.sameHistoryEncryption(ctx, udid, manifest, fallback) {
		gen, continued, err := app.generationRegistry().continueHistoryGeneration(udid, fallback, digest)
		if err != nil {
			return fallback, err
		}
		if continued {
			return gen, nil
		}
	}
	return app.generationRegistry().historyBackupGeneration(udid, kind, digest)
}

// 原始摘要继续保护每点来源，规范化身份只消除条目排序差异。
// 全量重建密钥包时，必须用同一历史密码分别验证前后来源，不能仅凭保存的密码猜测。
func (app *application) sameHistoryEncryption(ctx context.Context, udid string, manifest map[string]any, previous backupstore.Generation) bool {
	if previous.Kind != "encrypted" || previous.KeybagDigest == "" {
		return false
	}
	newData, ok := manifest["BackupKeyBag"].([]byte)
	if !ok {
		return false
	}
	newBag, ok := parseBackupKeybag(newData)
	if !ok {
		return false
	}
	st, err := app.backupStorage.deviceState(udid)
	if err != nil || st.Phase != "active" || st.CurrentDeleted || st.LatestPoint == "" {
		return false
	}
	store, err := app.backupStorage.store(st.LatestStore)
	if err != nil {
		return false
	}
	catalog, err := store.Snapshot()
	if err != nil {
		return false
	}
	point, ok := catalog.Points[st.LatestPoint]
	if !ok || point.State != "normal" || !sameBackupGeneration(point.Generation, previous) {
		return false
	}
	lease, err := store.Acquire(point.ID)
	if err != nil {
		return false
	}
	defer lease.Close()
	oldManifest, err := app.plistLimit().readPlist(ctx, lease.Root, "Manifest.plist", nil)
	if err != nil || oldManifest["IsEncrypted"] != true || historyKeybagDigest(oldManifest) != point.Generation.KeybagDigest {
		return false
	}
	oldData, ok := oldManifest["BackupKeyBag"].([]byte)
	if !ok {
		return false
	}
	oldBag, ok := parseBackupKeybag(oldData)
	if !ok {
		return false
	}
	if oldBag.identity() == newBag.identity() {
		return ctx.Err() == nil
	}
	password, err := app.generationRegistry().password(udid, previous.CredentialRef)
	if err != nil || password == "" {
		return false
	}
	return backupKeybagPasswordMatches(ctx, oldData, password) && backupKeybagPasswordMatches(ctx, newData, password)
}

func historyKeybagDigest(manifest map[string]any) string {
	keybag, ok := manifest["BackupKeyBag"].([]byte)
	if !ok || len(keybag) == 0 {
		return ""
	}
	digest := sha256.Sum256(keybag)
	return hex.EncodeToString(digest[:])
}
func (app *application) finishBackupHistory(job *backupJob, run *backupHistoryRun, check *backupCheckResult, at time.Time) {
	if run == nil {
		return
	}
	if !run.active {
		if check.State == "passed" {
			gen, err := app.generationForHistoryResult(job.ctx, job.udid, run.work.Directory, run.state.WritableGeneration)
			if err == nil {
				run.state.WritableGeneration = gen
				run.state.WritableCompletedAt = at
				run.state.CurrentDeleted = false
				run.state.CurrentReset = false
				err = app.backupStorage.saveDevice(job.udid, run.state)
			}
			if err != nil {
				app.setHistoryJobState(job, "uncertain")
				app.addErrorLog(job.udid, fmt.Sprintf("event=backup.current_metadata_failed error=%v", err))
			} else {
				check.Freshness = "current"
				app.bindCurrentHistoryCheck(job.udid, run.work.Parent, check)
				func() {
					app.mu.Lock()
					defer app.mu.Unlock()
					app.markCheckSourceUnsafe(job.udid, check)
					if app.backupCheckResults == nil {
						app.backupCheckResults = make(map[string]backupCheckResult)
					}
					app.backupCheckResults[job.udid] = *check
				}()
				if app.backupJobRecords != nil {
					app.backupJobRecords.setCheck(job.id, *check)
				}
			}
		}
		return
	}
	app.runForegroundHistorySealing(job, run, check, at)
}
func (app *application) setHistoryJobState(job *backupJob, state string) {
	job.historyState = state
	if app.backupJobRecords != nil {
		app.backupJobRecords.setHistory(job.id, state)
	}
}
func (s *backupJobStore) setHistory(id, state string) {
	s.mu.Lock()
	if r := s.records[id]; r != nil && !s.closed {
		r.Summary.HistoryState = state
		s.changedUnsafe(r)
	}
	s.mu.Unlock()
	s.signal()
}

// reconcileHistoryLatest repairs the application reference after a store commit
// completed but the registry save did not. It never invents or republishes data.
func (m *backupStorage) reconcileHistoryLatest(udid string) (historyDeviceState, error) {
	st, err := m.deviceState(udid)
	if err != nil || st.EpochID == "" || st.Phase == "disabled" || st.Phase == "disabling" {
		return st, err
	}
	if st.PointDeletion != nil {
		ctx, cancel := context.WithTimeout(context.Background(), historyIOTimeout)
		defer cancel()
		st, err = m.finishHistoryPointDeletion(ctx, udid, st)
		if err != nil {
			return st, err
		}
	}
	stores, err := m.deviceStores(udid)
	if err != nil {
		return st, err
	}
	var latest backupstore.Point
	migrationCommitted := false
	for _, s := range stores {
		c, err := s.Snapshot()
		if err != nil {
			return st, err
		}
		for _, p := range c.Points {
			// 开启周期的首个结果只能由迁移提交；正常和待确认结果均证明
			// 导入已落盘。登记失败后不能再次复制来源，旧周期不参与对账。
			if st.Phase == "enabling" && p.EpochID == st.EpochID {
				migrationCommitted = true
			}
			if p.State == "normal" && p.EpochID == st.EpochID && (st.DeletedAt.IsZero() || p.CommittedAt.After(st.DeletedAt)) && (latest.ID == "" || p.CommittedAt.After(latest.CommittedAt) || p.CommittedAt.Equal(latest.CommittedAt) && p.ID > latest.ID) {
				latest = p
			}
		}
	}
	changed := migrationCommitted && !st.MigrationDone
	if changed {
		st.MigrationDone = true
	}
	if latest.ID != "" && (st.LatestPoint != latest.ID || st.LatestStore != latest.StoreID) {
		st.LatestPoint, st.LatestStore = latest.ID, latest.StoreID
		st.CurrentDeleted = false
		st.CurrentReset = false
		changed = true
	}
	if changed {
		err = m.saveDevice(udid, st)
	}
	return st, err
}

func (app *application) historyUnpackRoot(udid, source string) (string, error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return source, nil
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return "", err
	}
	if st.EpochID == "" {
		return source, nil
	}
	// Derived files are outside both immutable objects and writable backup sets.
	root := filepath.Join(st.Root, ".iosbackup-unpacked", "v1", udid, indexDigest(source))
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	return root, nil
}

// acquireHistoryRead pins an immutable source for a complete external query.
// The configured root is never replaced with an old legacy source on an error.
func (app *application) acquireHistoryRead(udid, configuredRoot string) (string, func(), error) {
	root, release, _, err := app.acquireHistorySource(udid, configuredRoot)
	return root, release, err
}

// 来源身份与读取租约一次解析，避免把旧代基线误标为当前数据。
func (app *application) acquireHistorySource(udid, configuredRoot string) (string, func(), historyCurrentSourceView, error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	noop := func() {}
	source := historyCurrentSourceView{Kind: "current"}
	if m == nil {
		return configuredRoot, noop, source, nil
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return "", nil, source, err
	}
	if st.EpochID == "" || st.Root != filepath.Clean(configuredRoot) {
		return configuredRoot, noop, source, nil
	}
	if st.CurrentDeleted {
		source.Kind = "missing"
		return "", nil, source, os.ErrNotExist
	}
	if st.Phase == "disabled" || (st.Phase == "enabling" && !st.MigrationDone && st.WritableID != "") || (st.Phase == "disabling" && st.TransitionSource == "current") {
		source.StoreID = st.WritableStore
		store, err := m.store(st.WritableStore)
		if err != nil {
			return "", nil, source, err
		}
		work, err := store.WorkLocation(st.WritableID)
		if err != nil {
			return "", nil, source, err
		}
		return work.Parent, noop, source, nil
	}
	if (st.Phase == "enabling" && !st.MigrationDone && st.LatestPoint == "") || (st.Phase == "disabling" && st.TransitionSource == "legacy") {
		return configuredRoot, noop, source, nil
	}
	if st.LatestPoint == "" {
		source.Kind = "missing"
		if st.Phase == "active" {
			return "", nil, source, os.ErrNotExist
		}
		return "", nil, source, backupstore.ErrBusy
	}
	source.Kind, source.PointID, source.StoreID = "point", st.LatestPoint, st.LatestStore
	s, err := m.store(st.LatestStore)
	if err != nil {
		return "", nil, source, err
	}
	lease, err := s.Acquire(st.LatestPoint)
	if err != nil {
		return "", nil, source, err
	}
	return filepath.Dir(lease.Directory), func() { _ = lease.Close() }, source, nil
}

// Restore may update backup metadata. A managed source is therefore copied to
// a disposable work set, and only that set is ever passed to the device tool.
func (app *application) prepareHistoryRestore(ctx context.Context, udid, configuredRoot string) (string, func(), error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return configuredRoot, func() {}, nil
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return "", nil, err
	}
	if st.EpochID == "" || st.Root != filepath.Clean(configuredRoot) {
		return configuredRoot, func() {}, nil
	}
	releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
	if err != nil {
		return "", nil, err
	}
	defer releaseAllWarm()
	sourceRoot, release, err := app.acquireHistoryRead(udid, configuredRoot)
	if err != nil {
		return "", nil, err
	}
	defer release()
	s, err := m.store(st.StoreID)
	if err != nil {
		return "", nil, err
	}
	storePath, _ := m.storePath(st.StoreID)
	if !app.ensureWritableHeadroomBeforePersist(ctx, "", true, storePath, app.paths.ConfigsRoot) {
		return "", nil, backupstore.ErrCapacity
	}
	work, err := s.NewWork(newBackupSessionID())
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), historyIOTimeout)
		defer cancel()
		if err := s.AbortWork(ctx, work.ID); err != nil {
			app.addErrorLog(udid, fmt.Sprintf("event=backup.history_cleanup_failed error=%v", err))
		}
	}
	copyRestore := func(w backupstore.Work) error {
		select {
		case m.slot <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		_, copyErr := backupstore.CopyTree(ctx, filepath.Join(sourceRoot, udid), w.Directory, backupstore.CopyOptions{
			PreferClone: true,
			Concurrency: app.runtimeConfig.CopyConcurrency,
			Capacity:    preBackupStorageCapacity,
		})
		<-m.slot
		return copyErr
	}
	err = copyRestore(work)
	if err != nil && isHistoryCapacityError(err) && !errors.Is(err, backupstore.ErrUncertain) {
		cleanup()
		if evicted := app.evictReadyWarmWorkdirs(ctx); evicted > 0 {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_restore_capacity_retry evicted_warm=%d error=%v", evicted, err))
			work, err = s.NewWork(newBackupSessionID())
			if err != nil {
				return "", nil, err
			}
			cleanup = func() {
				ctx, cancel := context.WithTimeout(context.Background(), historyIOTimeout)
				defer cancel()
				if err := s.AbortWork(ctx, work.ID); err != nil {
					app.addErrorLog(udid, fmt.Sprintf("event=backup.history_cleanup_failed error=%v", err))
				}
			}
			err = copyRestore(work)
			if err != nil {
				cleanup()
				return "", nil, err
			}
		} else {
			return "", nil, err
		}
	} else if err != nil {
		cleanup()
		return "", nil, err
	}
	return work.Parent, cleanup, nil
}

// Translate a captured managed source to the configured current-backup key only
// while it still refers to that exact source; never re-label an old result.
func (app *application) bindCurrentHistoryCheck(udid, actualRoot string, result *backupCheckResult) {
	app.mu.RLock()
	root := app.paths.BackupsRoot
	if cfg := app.configs[udid]; cfg != nil && cfg.BackupDirectory != "" {
		root = cfg.BackupDirectory
	}
	app.mu.RUnlock()
	actual, err := app.historySourceRoot(udid, root)
	if err == nil && filepath.Clean(actual) == filepath.Clean(actualRoot) {
		absolute, err := filepath.Abs(root)
		if err == nil {
			result.SourceKey = indexDigest(filepath.Clean(absolute) + "\x00" + udid)
		}
		app.mu.RLock()
		if source := app.currentCheckSourceUnsafe(udid); source.managed {
			result.SourceRef = source.ref
		}
		app.mu.RUnlock()
	}
}

// Query credentials follow the captured source, not the device's current alias.
func (app *application) backupPasswordEnvAt(udid, sourceRoot string) ([]string, error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return app.backupPasswordEnv(udid), nil
	}
	cleanSource := filepath.Clean(sourceRoot)
	m.mu.Lock()
	var storeID, pointID, workStoreID, workID string
	for _, location := range m.locations.Stores {
		if location.UDID != udid {
			continue
		}
		if filepath.Dir(cleanSource) == filepath.Join(location.Path, "objects") {
			storeID, pointID = location.ID, filepath.Base(cleanSource)
			break
		}
		if filepath.Dir(cleanSource) == filepath.Join(location.Path, "work") {
			workStoreID, workID = location.ID, filepath.Base(cleanSource)
			break
		}
	}
	m.mu.Unlock()
	if storeID != "" {
		store, err := m.store(storeID)
		if err != nil {
			return nil, err
		}
		c, err := store.Snapshot()
		if err != nil {
			return nil, err
		}
		p, ok := c.Points[pointID]
		if !ok {
			return nil, backupstore.ErrConflict
		}
		return app.historyGenerationPasswordEnv(udid, p.Generation)
	}
	if workStoreID == "" {
		return app.backupPasswordEnv(udid), nil
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return nil, err
	}
	// disabled 以及 enabling/disabling 过渡中指向受管可写副本的状态都使用 WritableGeneration，
	// 与 acquireHistorySource 的来源选择保持一致；仅当 sourceRoot 确实落在该 store 的 work 目录时才打开 store。
	if st.WritableID == workID && st.WritableStore == workStoreID && !st.CurrentDeleted {
		store, err := m.store(st.WritableStore)
		if err != nil {
			return nil, err
		}
		w, err := store.WorkLocation(st.WritableID)
		if err != nil {
			return nil, err
		}
		if w.Parent == cleanSource {
			return app.historyGenerationPasswordEnv(udid, st.WritableGeneration)
		}
	}
	return app.backupPasswordEnv(udid), nil
}
func (app *application) historyGenerationPasswordEnv(udid string, g backupstore.Generation) ([]string, error) {
	if g.Kind != "encrypted" || g.CredentialRef == "" {
		return nil, nil
	}
	pw, err := app.generationRegistry().password(udid, g.CredentialRef)
	if err != nil {
		// 元数据/ID 非法仍按错误返回；其余秘密缺失、主密钥未加载或密钥不匹配解密失败
		// 与 backupPasswordEnv 保持一致，视作无可用密码继续走加密清单预检以返回 api.backup_password_missing。
		if errors.Is(err, backupstore.ErrInvalid) {
			return nil, err
		}
		return nil, nil
	}
	if pw == "" {
		return nil, nil
	}
	return []string{"BACKUP_PASSWORD=" + pw}, nil
}

// The legacy delete action may delete only the isolated writable current set.
func (app *application) deleteHistoryCurrent(udid, path string) (bool, error) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil {
		return false, nil
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return false, err
	}
	if st.EpochID == "" {
		return false, nil
	}
	if st.Phase != "disabled" {
		return true, backupstore.ErrConflict
	}
	store, err := m.store(st.WritableStore)
	if err != nil {
		return true, err
	}
	work, err := store.WorkLocation(st.WritableID)
	if err != nil {
		return true, err
	}
	if work.Directory != path {
		return false, nil
	}
	// Save delete intent first. A restart can finish this owned cleanup, but cannot
	// silently rebuild the deleted current set from a retained historical point.
	st.CurrentDeleted = true
	st.CurrentReset = false
	st.DeletedAt = app.nowTime().UTC()
	if err = m.saveDevice(udid, st); err != nil {
		return true, err
	}
	ctx, cancel := context.WithTimeout(app.rootCtx, historyIOTimeout)
	defer cancel()
	return true, store.AbortWork(ctx, work.ID)
}

func (app *application) historyImportCompletion(ctx context.Context, dir string, st historyDeviceState) time.Time {
	if st.WritableID != "" {
		return st.WritableCompletedAt
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return time.Time{}
	}
	defer root.Close()
	for _, field := range [][2]string{{"Status.plist", "Date"}, {"Info.plist", "Last Backup Date"}} {
		if ctx.Err() != nil {
			return time.Time{}
		}
		values, err := app.plistLimit().readPlist(ctx, root, field[0], nil)
		if err != nil {
			continue
		}
		if value, ok := values[field[1]]; ok {
			if at, ok := value.(time.Time); ok && !at.IsZero() {
				return at
			}
		}
	}
	return time.Time{}
}
func (app *application) importHistoryGeneration(ctx context.Context, udid, dir string, st historyDeviceState) (backupstore.Generation, error) {
	kind := "unknown"
	keybag := ""
	root, err := os.OpenRoot(dir)
	if err == nil {
		values, e := app.plistLimit().readPlist(ctx, root, "Manifest.plist", nil)
		root.Close()
		if e == nil {
			if encrypted, ok := values["IsEncrypted"].(bool); ok {
				kind = "unencrypted"
				if encrypted {
					kind = "encrypted"
					keybag = historyKeybagDigest(values)
				}
			}
		}
	}
	if st.WritableID != "" && st.WritableGeneration.Validate() == nil && st.WritableGeneration.Kind == kind && (kind != "encrypted" || keybag != "" && keybag == st.WritableGeneration.KeybagDigest) {
		return st.WritableGeneration, nil
	}
	return app.generationRegistry().historyImportGeneration(udid, kind)
}

// In-place writes to the isolated current set invalidate its previous completion
// and credential evidence before the tool can mutate any file.
func (app *application) startHistoryCurrentWrite(job *backupJob, run *backupHistoryRun) error {
	if run == nil || run.active {
		return nil
	}
	if err := job.ctx.Err(); err != nil {
		return err
	}
	run.state.WritableCompletedAt = time.Time{}
	run.state.WritableGeneration = backupstore.Generation{}
	if err := app.backupStorage.saveDevice(job.udid, run.state); err != nil {
		app.setHistoryJobState(job, "uncertain")
		return err
	}
	return nil
}

func historyCheckEvidence(r backupCheckResult) backupstore.Check {
	return backupstore.Check{State: r.State, Scope: r.Kind, CheckedAt: r.CompletedAt, PlistFile: r.PlistFile, PlistLimitMiB: r.PlistLimitMiB, Reason: r.Reason, MetadataComplete: r.MetadataComplete, ManifestComplete: r.ManifestComplete, RecordsChecked: r.RecordsChecked, ObjectsChecked: r.ObjectsChecked, MissingObjects: r.MissingObjects, InvalidRecords: r.InvalidRecords, UnsupportedRecords: r.UnsupportedRecords}
}
