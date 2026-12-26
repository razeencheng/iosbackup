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
	"sort"
	"sync"
	"syscall"
	"time"

	"iosbackup/internal/backupstore"
)

const (
	defaultWarmReflinkMinFreeBytes uint64 = 4 << 30
	defaultWarmMinFreeBytes        uint64 = 20 << 30
	warmReflinkMinFreeInodes       uint64 = 65536
	warmCopyMinFreeInodes          uint64 = 262144
)

// warmWorkEntry 仅驻留进程内存：绝不落盘额外 JSON 文件，也不执行预热期 SyncWork。
// 容器重启或断电后内存清空，既有 reclaimHistoryWork 自动清理残留 work/ 并在闲时重热。
type warmWorkEntry struct {
	UDID             string
	StoreID          string
	WorkID           string
	BaselineStore    string
	BaselinePoint    string
	Generation       backupstore.Generation
	Root             string
	Cloned           bool
	Bytes            int64
	RootPlistsSHA256 string
	ManifestDBID     string
	PreparedAt       time.Time
}

type warmRun struct {
	cancel        context.CancelFunc
	done          chan struct{}
	baselineStore string
	baselinePoint string
}

// historyWarmCoordinator 管理纯内存瞬态热工作副本。
// 锁序铁律：app.mu → warm.mu（纯内存叶子锁，绝不持 warm.mu 等待 backupStorage.slot、调用 Store.* 或阻塞等待 <-done）。
type historyWarmCoordinator struct {
	mu           sync.Mutex
	ready        map[string]warmWorkEntry
	running      map[string]*warmRun
	pending      map[string]bool
	blocked      map[string]int
	blockedAll   int
	cloneSupport map[string]bool
	wakeCh       chan struct{}
}

func newHistoryWarmCoordinator() *historyWarmCoordinator {
	return &historyWarmCoordinator{
		ready:        make(map[string]warmWorkEntry),
		running:      make(map[string]*warmRun),
		pending:      make(map[string]bool),
		blocked:      make(map[string]int),
		cloneSupport: make(map[string]bool),
		wakeCh:       make(chan struct{}, 1),
	}
}

func (app *application) warmController() *historyWarmCoordinator {
	// 严禁在 warmController() 内获取 app.mu 写锁，避免与持 RLock 调用方死锁或加剧热锁竞争。
	app.warmOnce.Do(func() {
		if app.warm == nil {
			app.warm = newHistoryWarmCoordinator()
		}
	})
	return app.warm
}

func (w *historyWarmCoordinator) wakeIfPending() {
	if w == nil {
		return
	}
	w.mu.Lock()
	shouldWake := w.blockedAll == 0 && len(w.pending) > 0
	w.mu.Unlock()
	if shouldWake {
		select {
		case w.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (w *historyWarmCoordinator) setRunningBaseline(udid string, run *warmRun, storeID, pointID string) {
	if w == nil || run == nil {
		return
	}
	w.mu.Lock()
	if w.running[udid] == run {
		run.baselineStore = storeID
		run.baselinePoint = pointID
	}
	w.mu.Unlock()
}

func (w *historyWarmCoordinator) isHoldingLease(storeID, pointID string) bool {
	if w == nil || storeID == "" || pointID == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.running {
		if r != nil && r.baselineStore == storeID && r.baselinePoint == pointID {
			return true
		}
	}
	return false
}

func (w *historyWarmCoordinator) reset() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.ready = make(map[string]warmWorkEntry)
	w.pending = make(map[string]bool)
	w.cloneSupport = make(map[string]bool)
	w.mu.Unlock()
}

func (w *historyWarmCoordinator) schedule(udid string) {
	if w == nil || udid == "" {
		return
	}
	w.mu.Lock()
	w.pending[udid] = true
	w.mu.Unlock()
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *historyWarmCoordinator) peekReady(udid string) (warmWorkEntry, bool) {
	if w == nil || udid == "" {
		return warmWorkEntry{}, false
	}
	w.mu.Lock()
	entry, ok := w.ready[udid]
	w.mu.Unlock()
	return entry, ok
}

func (w *historyWarmCoordinator) popReady(udid string) (warmWorkEntry, bool) {
	if w == nil || udid == "" {
		return warmWorkEntry{}, false
	}
	w.mu.Lock()
	entry, ok := w.ready[udid]
	if ok {
		delete(w.ready, udid)
	}
	w.mu.Unlock()
	return entry, ok
}

func (w *historyWarmCoordinator) popAllReadyExcept(keepUDID string) []warmWorkEntry {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if len(w.ready) == 0 {
		w.mu.Unlock()
		return nil
	}
	entries := make([]warmWorkEntry, 0, len(w.ready))
	for udid, entry := range w.ready {
		if keepUDID != "" && udid == keepUDID {
			continue
		}
		entries = append(entries, entry)
		delete(w.ready, udid)
	}
	w.mu.Unlock()
	return entries
}

// evictReadyWarmWorkdirs 回收其他设备可丢弃的就绪热副本，为容量受限的前台正式备份让路。
func (app *application) evictReadyWarmWorkdirs(ctx context.Context) int {
	return app.evictReadyWarmWorkdirsExcept(ctx, "")
}

func (app *application) evictReadyWarmWorkdirsExcept(ctx context.Context, keepUDID string) int {
	entries := app.warmController().popAllReadyExcept(keepUDID)
	for _, entry := range entries {
		app.addInfoLog(entry.UDID, fmt.Sprintf("event=backup.history_warm_evicted reason=foreground_capacity work_id=%s", entry.WorkID))
		app.abortWarmEntry(ctx, entry)
	}
	return len(entries)
}

// blockAndPreempt 阻塞式抢占指定设备（udid=="" 表示全部设备）的在途预热，并在 release() 前阻止新预热启动。
// 返回 nil 时，保证目标范围的后台预热协程已完全退出、读 Lease 与 m.slot 已释放，杜绝 ENOTEMPTY 与 ErrBusy。
func (w *historyWarmCoordinator) blockAndPreempt(ctx context.Context, udid string) (func(), error) {
	if w == nil {
		return func() {}, nil
	}
	var runs []*warmRun
	w.mu.Lock()
	if udid == "" {
		w.blockedAll++
		for runUDID, r := range w.running {
			// 其他设备前台任务临时借用 m.slot 抢占时，保留排队意图并在释放后自动续热。
			w.pending[runUDID] = true
			runs = append(runs, r)
		}
	} else {
		w.blocked[udid]++
		delete(w.pending, udid)
		if r := w.running[udid]; r != nil {
			runs = append(runs, r)
		}
	}
	for _, r := range runs {
		r.cancel()
	}
	w.mu.Unlock()

	released := false
	release := func() {
		w.mu.Lock()
		if released {
			w.mu.Unlock()
			return
		}
		released = true
		if udid == "" {
			if w.blockedAll > 0 {
				w.blockedAll--
			}
		} else {
			if w.blocked[udid] > 1 {
				w.blocked[udid]--
			} else {
				delete(w.blocked, udid)
			}
		}
		shouldWake := w.blockedAll == 0 && len(w.pending) > 0
		w.mu.Unlock()
		if shouldWake {
			select {
			case w.wakeCh <- struct{}{}:
			default:
			}
		}
	}

	for _, r := range runs {
		select {
		case <-r.done:
		case <-ctx.Done():
			release()
			return func() {}, ctx.Err()
		}
	}
	return release, nil
}

// invalidateAndPreempt 同步抢占在途预热、摘除内存热副本并安全回收对应 work 目录。
func (app *application) invalidateAndPreemptWarmWork(ctx context.Context, udid string) (func(), error) {
	w := app.warmController()
	release, err := w.blockAndPreempt(ctx, udid)
	if err != nil {
		return func() {}, err
	}
	if udid != "" {
		if entry, ok := w.popReady(udid); ok {
			app.abortWarmEntry(ctx, entry)
		}
	}
	return release, nil
}

func (app *application) abortWarmEntry(ctx context.Context, entry warmWorkEntry) {
	app.mu.RLock()
	m := app.backupStorage
	app.mu.RUnlock()
	if m == nil || entry.StoreID == "" || entry.WorkID == "" {
		return
	}
	s, err := m.store(entry.StoreID)
	if err != nil {
		return
	}
	// 已从内存摘除的热工作副本必须完成磁盘回收，不因调用方 HTTP/任务 ctx 取消而遗留孤儿 work/。
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), historyIOTimeout)
	defer cancel()
	if err := s.AbortWork(abortCtx, entry.WorkID); err != nil && !errors.Is(err, os.ErrNotExist) {
		app.addWarnLog(entry.UDID, fmt.Sprintf("event=backup.history_warm_abort_failed work_id=%s error=%v", entry.WorkID, err))
	}
}

// isProtectedWarmWork 供 reclaimHistoryWork 调用：仅当内存热副本与当前活跃基线、目录及当前代际严格一致时才免于回收。
func (app *application) isProtectedWarmWork(udid string, st historyDeviceState, storeID, workID string) bool {
	if st.Phase != "active" || st.CurrentDeleted || st.LatestPoint == "" {
		return false
	}
	entry, ok := app.warmController().peekReady(udid)
	if !ok {
		return false
	}
	if entry.StoreID != storeID ||
		entry.WorkID != workID ||
		entry.StoreID != st.StoreID ||
		entry.BaselineStore != st.LatestStore ||
		entry.BaselinePoint != st.LatestPoint ||
		entry.Root != st.Root {
		return false
	}
	if gen, err := app.generationRegistry().historyGeneration(udid, ""); err == nil && gen.Kind != "unknown" {
		if !sameBackupGeneration(entry.Generation, gen) {
			return false
		}
	}
	app.mu.RLock()
	cfgRoot := app.paths.BackupsRoot
	if cfg := app.configs[udid]; cfg != nil && cfg.BackupDirectory != "" {
		cfgRoot = cfg.BackupDirectory
	}
	app.mu.RUnlock()
	if absRoot, err := filepath.Abs(cfgRoot); err == nil && filepath.Clean(absRoot) != st.Root {
		return false
	}
	return true
}

func (app *application) historyWarmupLoop(ctx context.Context) {
	w := app.warmController()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		}
		// 单次唤醒内每个设备至多尝试一次：若设备因 checkInProgress 暂缓并重新放回 pending，
		// 本轮跳过它先服务其余设备，随后回到 select 等待 checkAndBackup defer 唤醒，杜绝满核忙等与饿死。
		tried := make(map[string]bool)
		for {
			if ctx.Err() != nil {
				return
			}
			udid := w.nextPendingExcept(tried)
			if udid == "" {
				break
			}
			tried[udid] = true
			app.prepareWarmWorkForDevice(ctx, udid)
		}
	}
}

func (w *historyWarmCoordinator) nextPendingExcept(skip map[string]bool) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.blockedAll > 0 || len(w.pending) == 0 {
		return ""
	}
	udids := make([]string, 0, len(w.pending))
	for udid := range w.pending {
		if skip[udid] || w.blocked[udid] > 0 || w.running[udid] != nil {
			continue
		}
		udids = append(udids, udid)
	}
	if len(udids) == 0 {
		return ""
	}
	sort.Strings(udids)
	chosen := udids[0]
	delete(w.pending, chosen)
	return chosen
}

func (app *application) warmWorkdirMode() string {
	mode := app.runtimeConfig.WarmWorkdirMode
	if mode == "" {
		return "auto"
	}
	return mode
}

func (app *application) warmReflinkFloor() uint64 {
	if app.warmReflinkMinFreeOverride > 0 {
		return app.warmReflinkMinFreeOverride
	}
	return defaultWarmReflinkMinFreeBytes
}

func (app *application) warmSupportsClone(ctx context.Context, storeID string, targetStore *backupstore.Store) (bool, error) {
	w := app.warmController()
	w.mu.Lock()
	cached, ok := w.cloneSupport[storeID]
	w.mu.Unlock()
	if ok {
		return cached, nil
	}
	var (
		supported bool
		err       error
	)
	if app.warmCloneProbe != nil {
		supported, err = app.warmCloneProbe(ctx, targetStore)
	} else {
		supported, err = targetStore.ProbeClone(ctx)
	}
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	w.cloneSupport[storeID] = supported
	w.mu.Unlock()
	return supported, nil
}

func (app *application) prepareWarmWorkForDevice(parentCtx context.Context, udid string) {
	mode := app.warmWorkdirMode()
	if mode == "off" {
		return
	}
	w := app.warmController()
	runCtx, cancel := context.WithTimeout(parentCtx, historyIOTimeout)
	run := &warmRun{cancel: cancel, done: make(chan struct{})}

	// 严格遵守 app.mu → warm.mu 锁序，原子检查前台忙状态并登记在途预热，消除 TOCTOU 窗口。
	var m *backupStorage
	var cfgCopy *backupConfig
	var backupsRoot string
	app.mu.RLock()
	checkBusy := app.checkInProgress[udid]
	otherBackupBusy := len(app.backupInProgress) > 0 && !app.backupInProgress[udid]
	hardBusy := app.backupInProgress[udid] ||
		app.sealingInProgress[udid] ||
		app.deviceRemovalBlockedUnsafe(udid) != nil
	busy := hardBusy || checkBusy || otherBackupBusy
	if !busy && app.configs[udid] != nil {
		cp := *app.configs[udid]
		cfgCopy = &cp
	}
	backupsRoot = app.paths.BackupsRoot
	m = app.backupStorage
	if m != nil && !hardBusy {
		w.mu.Lock()
		if checkBusy || otherBackupBusy {
			// 自动备份收尾阶段 checkInProgress 尚未释放，或其他设备正在前台传输时保留待办，待结束后唤醒。
			if w.blocked[udid] == 0 {
				w.pending[udid] = true
			}
			busy = true
		} else if cfgCopy != nil && !cfgCopy.HistoryPolicyPending {
			if w.blockedAll == 0 && w.blocked[udid] == 0 && w.running[udid] == nil {
				w.running[udid] = run
			} else {
				// 仅因跨设备全局抢占（blockedAll > 0）暂缓时重新排队，待全局抢占释放后自动续热。
				if w.blockedAll > 0 && w.blocked[udid] == 0 && w.running[udid] == nil {
					w.pending[udid] = true
				}
				busy = true
			}
		} else {
			busy = true
		}
		w.mu.Unlock()
	} else {
		busy = true
	}
	app.mu.RUnlock()
	if busy {
		cancel()
		close(run.done)
		return
	}

	defer func() {
		cancel()
		w.mu.Lock()
		if w.running[udid] == run {
			delete(w.running, udid)
		}
		shouldWake := w.blockedAll == 0 && len(w.pending) > 0
		w.mu.Unlock()
		close(run.done)
		if shouldWake {
			select {
			case w.wakeCh <- struct{}{}:
			default:
			}
		}
	}()

	if app.sealingController().hasPendingOrActive(udid) {
		return
	}
	policy, err := cfgCopy.History.Normalize()
	if err != nil || !policy.Enabled {
		return
	}
	st, err := m.deviceState(udid)
	if err != nil || st.Phase != "active" || st.CurrentDeleted || st.LatestPoint == "" || st.StoreID == "" {
		return
	}
	// 校验设备当前配置的备份根目录与历史状态一致，防止改目录窗口内在旧卷预热。
	cfgRoot := backupsRoot
	if cfgCopy.BackupDirectory != "" {
		cfgRoot = cfgCopy.BackupDirectory
	}
	if absCfgRoot, absErr := filepath.Abs(cfgRoot); absErr == nil && filepath.Clean(absCfgRoot) != st.Root {
		return
	}
	gen, err := app.generationRegistry().historyGeneration(udid, "")
	if err != nil || gen.Kind == "unknown" {
		return
	}

	// 已存在匹配当前基线的就绪热副本时跳过重复预热。
	if existing, ok := w.peekReady(udid); ok &&
		existing.StoreID == st.StoreID &&
		existing.BaselineStore == st.LatestStore &&
		existing.BaselinePoint == st.LatestPoint &&
		sameBackupGeneration(existing.Generation, gen) &&
		existing.Root == st.Root {
		return
	}

	sourceStore, err := m.store(st.LatestStore)
	if err != nil {
		return
	}
	targetStore, err := m.store(st.StoreID)
	if err != nil {
		return
	}
	catalog, err := sourceStore.Snapshot()
	if err != nil {
		return
	}
	point, ok := catalog.Points[st.LatestPoint]
	if !ok || point.State != "normal" || !sameBackupGeneration(point.Generation, gen) {
		return
	}
	genState, err := app.generationRegistry().load(udid)
	if err != nil || !genState.compatibleBaseline(point, true) {
		return
	}
	if !app.plistLimit().historyBaselineMetadata(runCtx, sourceStore, point, gen) {
		return
	}

	storePath, ok := m.storePath(st.StoreID)
	if !ok {
		return
	}
	// 跨库（例如更换备份卷后最新点仍在旧库）无法执行同卷 Reflink 克隆：auto 模式直接跳过，不执行任何写入探针。
	if point.StoreID != st.StoreID && mode == "auto" {
		app.addInfoLog(udid, "event=backup.history_warm_skipped reason=cross_store_non_reflink")
		return
	}

	// 先做共享最低容量与已知 inode 门禁，再执行写入式 ProbeClone，防止满盘或零 inode 时可选预热把健康历史库标成 ErrUncertain。
	// 对动态分配 inode 的卷（如 Linux Btrfs 返回 InodesKnown=false）仅按字节门禁放行。
	capFn := preBackupStorageCapacity
	if capFn == nil {
		capFn = backupstore.StorageCapacity
	}
	capInfo, capErr := capFn(storePath)
	if capErr != nil || !capInfo.BytesKnown {
		app.addInfoLog(udid, "event=backup.history_warm_skipped reason=capacity_unknown")
		return
	}
	if capInfo.InodesKnown && capInfo.Inodes < warmReflinkMinFreeInodes {
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_warm_skipped reason=low_inodes available=%d required=%d", capInfo.Inodes, warmReflinkMinFreeInodes))
		return
	}
	need := app.warmReflinkFloor()
	if app.runtimeConfig.MinFreeBytes > need {
		need = app.runtimeConfig.MinFreeBytes
	}
	if capInfo.Bytes < need {
		app.addInfoLog(udid, fmt.Sprintf("event=backup.history_warm_skipped reason=low_space available=%d required=%d", capInfo.Bytes, need))
		return
	}

	supportsClone := false
	if point.StoreID == st.StoreID {
		supportsClone, err = app.warmSupportsClone(runCtx, st.StoreID, targetStore)
		if err != nil {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_warm_probe_failed error=%v", err))
			return
		}
		if mode == "auto" && !supportsClone {
			app.addInfoLog(udid, "event=backup.history_warm_skipped reason=non_reflink_auto")
			return
		}
	}

	reserveBytes := app.runtimeConfig.MinFreeBytes
	if !supportsClone {
		if capInfo.InodesKnown && capInfo.Inodes < warmCopyMinFreeInodes {
			app.addInfoLog(udid, fmt.Sprintf("event=backup.history_warm_skipped reason=low_inodes available=%d required=%d", capInfo.Inodes, warmCopyMinFreeInodes))
			return
		}
		if !point.BytesKnown || point.Bytes < 0 {
			app.addInfoLog(udid, "event=backup.history_warm_skipped reason=baseline_size_unknown")
			return
		}
		warmReserve := app.runtimeConfig.WarmMinFreeBytes
		if warmReserve == 0 {
			warmReserve = defaultWarmMinFreeBytes
		}
		if app.runtimeConfig.MinFreeBytes > warmReserve {
			warmReserve = app.runtimeConfig.MinFreeBytes
		}
		reserveBytes = warmReserve
		base := uint64(point.Bytes)
		if base > math.MaxUint64/2 {
			need = math.MaxUint64
		} else {
			if twice := base * 2; twice > need {
				need = twice
			}
			if base > math.MaxUint64-warmReserve {
				need = math.MaxUint64
			} else if withReserve := base + warmReserve; withReserve > need {
				need = withReserve
			}
		}
		if capInfo.Bytes < need {
			app.addInfoLog(udid, fmt.Sprintf("event=backup.history_warm_skipped reason=low_space available=%d required=%d", capInfo.Bytes, need))
			return
		}
	}

	// 使用合法的 jobPattern 前缀 "warm-"（不含冒号），被真实任务认领时通过 RebindWorkJob 原子改绑为 bkp-xxx。
	// auto 模式以及仅按克隆门槛放行的 always 模式均传 RequireClone=true，杜绝探针通过但逐文件回退物理拷贝绕过物理容量门禁。
	// EnsureWritableDirs=true 确保自有工作副本内只读子目录对属主可写，保证非特权回收及回滚 v1.6.1 均可安全删除而不改动已发布来源。
	warmJobID := "warm-" + point.ID
	work, report, err := m.prepareFromWithLeaseHook(runCtx, st.StoreID, warmJobID, point.StoreID, point.ID, backupstore.CopyOptions{
		PreferClone:        true,
		RequireClone:       mode == "auto" || supportsClone,
		EnsureWritableDirs: true,
		ReserveBytes:       reserveBytes,
		Concurrency:        app.runtimeConfig.CopyConcurrency,
		Capacity:           capFn,
	}, func(storeID, pointID string) func() {
		w.setRunningBaseline(udid, run, storeID, pointID)
		return func() {
			w.setRunningBaseline(udid, run, "", "")
		}
	})
	if err != nil {
		if errors.Is(err, backupstore.ErrCloneRequired) {
			w.mu.Lock()
			w.cloneSupport[st.StoreID] = false
			w.mu.Unlock()
			app.addInfoLog(udid, "event=backup.history_warm_skipped reason=clone_fallback_aborted")
			return
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_warm_failed baseline=%s error=%v", point.ID, err))
		}
		return
	}

	maxPlistBytes := int64(app.plistLimit())
	plistsHash, manifestID, fpErr := warmWorkFingerprint(work.Directory, maxPlistBytes)
	if fpErr != nil || runCtx.Err() != nil {
		if fpErr != nil && runCtx.Err() == nil {
			app.addWarnLog(udid, fmt.Sprintf("event=backup.history_warm_fingerprint_failed work_id=%s error=%v", work.ID, fpErr))
		}
		_ = targetStore.AbortWork(context.Background(), work.ID)
		return
	}

	entry := warmWorkEntry{
		UDID:             udid,
		StoreID:          st.StoreID,
		WorkID:           work.ID,
		BaselineStore:    point.StoreID,
		BaselinePoint:    point.ID,
		Generation:       gen,
		Root:             st.Root,
		Cloned:           report.Mode == "clone",
		Bytes:            report.Bytes,
		RootPlistsSHA256: plistsHash,
		ManifestDBID:     manifestID,
		PreparedAt:       app.nowTime(),
	}

	var replaced *warmWorkEntry
	w.mu.Lock()
	if runCtx.Err() == nil && w.blockedAll == 0 && w.blocked[udid] == 0 {
		if prev, had := w.ready[udid]; had && (prev.StoreID != entry.StoreID || prev.WorkID != entry.WorkID) {
			cp := prev
			replaced = &cp
		}
		w.ready[udid] = entry
	} else {
		cp := entry
		replaced = &cp
	}
	w.mu.Unlock()

	if replaced != nil {
		app.abortWarmEntry(context.Background(), *replaced)
		if replaced.WorkID == entry.WorkID {
			return
		}
	}
	app.addInfoLog(udid, fmt.Sprintf("event=backup.history_warm_ready work_id=%s baseline=%s mode=%s bytes=%d", entry.WorkID, entry.BaselinePoint, report.Mode, entry.Bytes))
}

// claimWarmWork 在 prepareBackupHistory 选定基线后尝试 O(1) 校验并认领就绪的热工作副本。
func (app *application) claimWarmWork(ctx context.Context, m *backupStorage, job *backupJob, storeID, sourceStore, baseline string, gen backupstore.Generation, root string) (backupstore.Work, warmWorkEntry, bool) {
	w := app.warmController()
	entry, ok := w.popReady(job.udid)
	if !ok {
		return backupstore.Work{}, warmWorkEntry{}, false
	}
	discard := func(reason string, cause error) (backupstore.Work, warmWorkEntry, bool) {
		if cause != nil {
			app.addInfoLog(job.udid, fmt.Sprintf("event=backup.history_warm_miss reason=%s work_id=%s error=%v", reason, entry.WorkID, cause))
		} else {
			app.addInfoLog(job.udid, fmt.Sprintf("event=backup.history_warm_miss reason=%s work_id=%s", reason, entry.WorkID))
		}
		app.abortWarmEntry(ctx, entry)
		return backupstore.Work{}, warmWorkEntry{}, false
	}
	if entry.StoreID != storeID ||
		entry.BaselineStore != sourceStore ||
		entry.BaselinePoint != baseline ||
		!sameBackupGeneration(entry.Generation, gen) ||
		entry.Root != root {
		return discard("baseline_mismatch", nil)
	}
	store, err := m.store(storeID)
	if err != nil {
		return discard("store_unavailable", err)
	}
	work, err := store.WorkLocation(entry.WorkID)
	if err != nil {
		return discard("work_unavailable", err)
	}
	plistsHash, manifestID, err := warmWorkFingerprint(work.Directory, int64(app.plistLimit()))
	if err != nil || plistsHash != entry.RootPlistsSHA256 || manifestID != entry.ManifestDBID {
		return discard("fingerprint_changed", err)
	}
	if err := store.RebindWorkJob(entry.WorkID, job.id); err != nil {
		return discard("rebind_failed", err)
	}
	mode := "copy"
	if entry.Cloned {
		mode = "clone"
	}
	app.reportHistoryPreparationWithMeta(job, backupstore.CopyReport{
		Phase:       "completed",
		Mode:        mode,
		Bytes:       entry.Bytes,
		TotalBytes:  entry.Bytes,
		TotalsKnown: true,
	}, "warm", nil)
	app.addInfoLog(job.udid, fmt.Sprintf("event=backup.history_warm_hit work_id=%s baseline=%s mode=%s", entry.WorkID, entry.BaselinePoint, mode))
	return work, entry, true
}

// warmWorkFingerprint 计算热副本的 O(1) 快速指纹：3 个根 plist 合并 SHA-256 + Manifest.db 文件身份。
// 诚实边界：仅用于快速核对核心元数据未被外力改动或缺失；不承诺防御外部直接原地覆写 .iosbackup-history 内部对象分片。
func warmWorkFingerprint(dir string, maxPlistBytes int64) (plistsSHA256, manifestID string, err error) {
	if maxPlistBytes <= 0 {
		maxPlistBytes = 64 << 20
	}
	before, err := os.Lstat(dir)
	if err != nil {
		return "", "", err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return "", "", backupstore.ErrUnsafe
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", "", err
	}
	defer root.Close()
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		return "", "", backupstore.ErrChanged
	}
	h := sha256.New()
	for _, name := range []string{"Info.plist", "Status.plist", "Manifest.plist"} {
		f, openErr := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return "", "", openErr
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxPlistBytes {
			f.Close()
			return "", "", backupstore.ErrUnsafe
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", name, info.Size())
		n, copyErr := io.Copy(h, io.LimitReader(f, info.Size()+1))
		closeErr := f.Close()
		if copyErr != nil {
			return "", "", copyErr
		}
		if closeErr != nil {
			return "", "", closeErr
		}
		if n != info.Size() {
			return "", "", backupstore.ErrChanged
		}
	}
	mf, err := root.OpenFile("Manifest.db", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", "", err
	}
	minfo, statErr := mf.Stat()
	closeErr := mf.Close()
	if statErr != nil {
		return "", "", statErr
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	if !minfo.Mode().IsRegular() {
		return "", "", backupstore.ErrUnsafe
	}
	var ino uint64
	if st, ok := minfo.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	manifestID = fmt.Sprintf("%d:%d:%d", minfo.Size(), minfo.ModTime().UnixNano(), ino)
	return hex.EncodeToString(h.Sum(nil)), manifestID, nil
}
