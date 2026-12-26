package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iosbackup/internal/backupstore"
	"iosbackup/internal/persistence"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type historyLocation struct {
	ID   string `json:"id"`
	UDID string `json:"udid"`
	Path string `json:"path"`
}
type historyLocations struct {
	Devices map[string]historyDeviceState `json:"devices,omitempty"`
	Schema  int                           `json:"schema"`
	Stores  []historyLocation             `json:"stores"`
}
type backupStorage struct {
	plistLimit    plistReadLimit
	recovery      map[string]backupstore.RecoveryReport
	mu            sync.Mutex
	uncertain     bool
	registry      string
	locations     historyLocations
	stores        map[string]*backupstore.Store
	unavailable   map[string]error
	recoverFailed map[string]bool
	preservedWork map[string]map[string]preservedWorkRecord
	warmProtected func(udid string, st historyDeviceState, storeID, workID string) bool
	slot          chan struct{}
	write         func(string, []byte, os.FileMode) error
}

func newBackupStorage(registry string, limit plistReadLimit) *backupStorage {
	return &backupStorage{
		plistLimit:    limit,
		recovery:      map[string]backupstore.RecoveryReport{},
		registry:      registry,
		slot:          make(chan struct{}, 1),
		stores:        map[string]*backupstore.Store{},
		unavailable:   map[string]error{},
		recoverFailed: map[string]bool{},
		preservedWork: map[string]map[string]preservedWorkRecord{},
		locations:     historyLocations{Schema: 1},
	}
}

// preservedWork 仅在当前进程内存中登记首次 StageSealing 失败的已完成副本，
// 防止同进程在线恢复或回收误删，不落盘额外 sidecar 文件。
func (m *backupStorage) markPreservedWorkRecord(rec preservedWorkRecord) {
	if rec.StoreID == "" || rec.WorkID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.preservedWork == nil {
		m.preservedWork = map[string]map[string]preservedWorkRecord{}
	}
	if m.preservedWork[rec.StoreID] == nil {
		m.preservedWork[rec.StoreID] = map[string]preservedWorkRecord{}
	}
	m.preservedWork[rec.StoreID][rec.WorkID] = rec
}

func (m *backupStorage) clearPreservedWork(storeID, workID string) {
	if storeID == "" || workID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.preservedWork[storeID] != nil {
		delete(m.preservedWork[storeID], workID)
		if len(m.preservedWork[storeID]) == 0 {
			delete(m.preservedWork, storeID)
		}
	}
}

func (m *backupStorage) isPreservedWork(storeID, workID string) bool {
	if storeID == "" || workID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.preservedWork[storeID][workID]
	return ok
}

func (m *backupStorage) isProtectedWarmWork(udid string, st historyDeviceState, storeID, workID string) bool {
	if m == nil || m.warmProtected == nil {
		return false
	}
	return m.warmProtected(udid, st, storeID, workID)
}

func (m *backupStorage) storePath(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, loc := range m.locations.Stores {
		if loc.ID == id {
			return loc.Path, true
		}
	}
	return "", false
}
func (m *backupStorage) load(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := persistence.ReadSecretFile(m.registry, 8<<20, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var locations historyLocations
	if err = decodeStrictJSON(data, &locations); err != nil {
		return err
	}
	if locations.Schema != 1 {
		return backupstore.ErrInvalid
	}
	ids := map[string]bool{}
	paths := map[string]bool{}
	for _, location := range locations.Stores {
		if !backupstore.ValidID(location.ID) || !udidPattern.MatchString(location.UDID) || !filepath.IsAbs(location.Path) || filepath.Clean(location.Path) != location.Path || filepath.Base(location.Path) != location.UDID || filepath.Base(filepath.Dir(location.Path)) != "v1" || filepath.Base(filepath.Dir(filepath.Dir(location.Path))) != ".iosbackup-history" || ids[location.ID] || paths[location.Path] {
			return backupstore.ErrInvalid
		}
		ids[location.ID] = true
		paths[location.Path] = true
	}
	dirty := false
	for udid, st := range locations.Devices {
		if !udidPattern.MatchString(udid) || !backupstore.ValidID(st.EpochID) || !ids[st.StoreID] || st.Count < 1 || st.Count > 365 || !filepath.IsAbs(st.Root) || filepath.Clean(st.Root) != st.Root {
			return backupstore.ErrInvalid
		}
		if st.Phase != "enabling" && st.Phase != "active" && st.Phase != "disabling" && st.Phase != "disabled" {
			return backupstore.ErrInvalid
		}
		if st.CurrentDeleted && st.DeletedAt.IsZero() || st.CurrentReset && !st.CurrentDeleted {
			return backupstore.ErrInvalid
		}
		if st.TransitionSource != "" && st.TransitionSource != "current" && st.TransitionSource != "normal" && st.TransitionSource != "legacy" {
			return backupstore.ErrInvalid
		}
		if st.TransitionSource == "current" && (st.WritableStore == "" || st.WritableID == "") {
			return backupstore.ErrInvalid
		}
		if st.WritableGeneration.ID != "" {
			fixed, changed, err := migrateLegacyUnencryptedGeneration(st.WritableGeneration)
			if err != nil {
				return err
			}
			if changed {
				st.WritableGeneration = fixed
				locations.Devices[udid] = st
				dirty = true
			}
		}
		for _, location := range locations.Stores {
			if location.ID == st.StoreID && location.UDID != udid {
				return backupstore.ErrInvalid
			}
		}
		refs := [][2]string{{st.LatestStore, st.LatestPoint}, {st.WritableStore, st.WritableID}, {st.RetiredStore, st.RetiredWork}}
		if pending := st.PointDeletion; pending != nil {
			if st.Phase != "active" || !st.CurrentDeleted || pending.Revision == 0 || pending.Generation.Validate() != nil {
				return backupstore.ErrInvalid
			}
			refs = append(refs, [2]string{pending.StoreID, pending.PointID})
		}
		for _, ref := range refs {
			if ref[0] == "" && ref[1] == "" {
				continue
			}
			if !ids[ref[0]] || !backupstore.ValidID(ref[1]) {
				return backupstore.ErrInvalid
			}
			for _, location := range locations.Stores {
				if location.ID == ref[0] && location.UDID != udid {
					return backupstore.ErrInvalid
				}
			}
		}
	}
	if dirty {
		// WriteFileAtomic 内部已对临时文件与父目录完成 Sync，迁移写盘成功后无需再次显式刷盘。
		if err = m.saveLocations(locations); err != nil {
			return fmt.Errorf("migrate backup storage registry %s: %w", m.registry, err)
		}
	} else {
		// Resolve a prior atomic-save uncertainty before permitting lifecycle changes.
		f, err := os.Open(m.registry)
		if err != nil {
			return err
		}
		err = f.Sync()
		f.Close()
		if err != nil {
			return err
		}
		d, err := os.Open(filepath.Dir(m.registry))
		if err != nil {
			return err
		}
		err = d.Sync()
		d.Close()
		if err != nil {
			return err
		}
	}
	m.locations = locations
	for _, location := range locations.Stores {
		if err = ctx.Err(); err != nil {
			return err
		}
		store, err := backupstore.Open(location.Path, location.UDID, location.ID)
		if err == nil {
			var report backupstore.RecoveryReport
			report, err = store.Recover(ctx)
			m.recovery[location.ID] = report
		}
		if err != nil {
			if store != nil {
				_ = store.Close()
				// Open 成功但 Recover 失败说明磁盘上存在真实库，绝不能被空纪元关闭历史例外放行。
				m.recoverFailed[location.ID] = true
			}
			m.unavailable[location.ID] = err
			continue
		}
		m.stores[location.ID] = store
	}
	return nil
}
func (m *backupStorage) save() error {
	return m.saveLocations(m.locations)
}
func (m *backupStorage) saveLocations(locations historyLocations) error {
	data, err := json.Marshal(locations)
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return backupstore.ErrCapacity
	}
	write := m.write
	if write == nil {
		write = persistence.WriteFileAtomic
	}
	return write(m.registry, data, 0600)
}
func (m *backupStorage) create(ctx context.Context, backupRoot, udid string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain {
		return "", backupstore.ErrUncertain
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !udidPattern.MatchString(udid) || !filepath.IsAbs(backupRoot) {
		return "", backupstore.ErrInvalid
	}
	canonical, err := filepath.EvalSymlinks(backupRoot)
	if err != nil {
		return "", err
	}
	path := filepath.Join(canonical, ".iosbackup-history", "v1", udid)
	for _, location := range m.locations.Stores {
		if location.Path == path {
			if m.unavailable[location.ID] != nil {
				return "", m.unavailable[location.ID]
			}
			if m.stores[location.ID] == nil {
				return "", backupstore.ErrUncertain
			}
			return location.ID, nil
		}
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", backupstore.ErrUncertain
	}
	id, err := backupstore.NewID()
	if err != nil {
		return "", err
	}
	// 先登记身份。即使创建后返回错误，若存储目录已存在也不自动重新认领。
	addedLoc := historyLocation{ID: id, UDID: udid, Path: path}
	m.locations.Stores = append(m.locations.Stores, addedLoc)
	if err = m.save(); err != nil {
		// 若注册表文件尚未写入该条目（例如原子替换前失败），回滚内存登记以便恢复后重试。
		if data, readErr := os.ReadFile(m.registry); errors.Is(readErr, os.ErrNotExist) {
			m.locations.Stores = m.locations.Stores[:len(m.locations.Stores)-1]
			return "", err
		} else if readErr == nil {
			var persisted historyLocations
			if decodeStrictJSON(data, &persisted) == nil {
				found := false
				for _, loc := range persisted.Stores {
					if loc.ID == id {
						found = true
						break
					}
				}
				if !found {
					m.locations.Stores = m.locations.Stores[:len(m.locations.Stores)-1]
					return "", err
				}
			}
		}
		m.unavailable[id] = err
		return "", err
	}
	failCreate := func(cause error) (string, error) {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			// 目标存储目录尚未建立，尝试回滚登记以便后续重试，避免新设备卡死。
			prevStores := m.locations.Stores
			filtered := make([]historyLocation, 0, len(prevStores))
			for _, loc := range prevStores {
				if loc.ID != id {
					filtered = append(filtered, loc)
				}
			}
			m.locations.Stores = filtered
			if saveErr := m.save(); saveErr == nil {
				delete(m.unavailable, id)
				return "", cause
			}
			m.locations.Stores = prevStores
			m.uncertain = true
		}
		m.unavailable[id] = cause
		return "", cause
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return failCreate(err)
	}
	defer root.Close()
	for _, dir := range []string{".iosbackup-history", filepath.Join(".iosbackup-history", "v1")} {
		if err = root.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return failCreate(err)
		}
		info, e := root.Lstat(dir)
		if e != nil || !info.IsDir() {
			return failCreate(backupstore.ErrUnsafe)
		}
		f, e := root.Open(dir)
		if e != nil {
			return failCreate(e)
		}
		e = f.Sync()
		f.Close()
		if e != nil {
			return failCreate(e)
		}
	}
	// 刷盘新建管理目录的父入口，避免重启只留下配置登记而目录未持久化。
	for _, dir := range []string{".", ".iosbackup-history"} {
		f, e := root.Open(dir)
		if e != nil {
			return failCreate(e)
		}
		e = f.Sync()
		f.Close()
		if e != nil {
			return failCreate(e)
		}
	}
	store, err := backupstore.Create(path, udid, id, time.Now().UTC())
	if err != nil {
		return failCreate(err)
	}
	m.stores[id] = store
	return id, nil
}
func (m *backupStorage) matchesStoreRoot(storeID, udid, dir string) bool {
	if storeID == "" || udid == "" || dir == "" {
		return false
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	want := filepath.Join(canonical, ".iosbackup-history", "v1", udid)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain || m.unavailable[storeID] != nil || m.stores[storeID] == nil {
		return false
	}
	for _, loc := range m.locations.Stores {
		if loc.ID == storeID && loc.UDID == udid {
			return loc.Path == want
		}
	}
	return false
}

func (m *backupStorage) deviceFreezeStorePaths(udid, targetRoot string) []string {
	var wantTarget string
	if targetRoot != "" {
		if canonical, err := filepath.EvalSymlinks(targetRoot); err == nil {
			wantTarget = filepath.Join(canonical, ".iosbackup-history", "v1", udid)
		}
	}
	type entry struct {
		path  string
		store *backupstore.Store
	}
	m.mu.Lock()
	var list []entry
	for _, loc := range m.locations.Stores {
		if loc.UDID == udid && loc.Path != "" && m.stores[loc.ID] != nil && m.unavailable[loc.ID] == nil {
			list = append(list, entry{path: loc.Path, store: m.stores[loc.ID]})
		}
	}
	m.mu.Unlock()
	var paths []string
	for _, item := range list {
		if wantTarget != "" && item.path == wantTarget {
			paths = append(paths, item.path)
			continue
		}
		snap, err := item.store.ReadSnapshot()
		if err != nil {
			paths = append(paths, item.path)
			continue
		}
		needsFreeze := false
		for _, pt := range snap.Points {
			if !pt.Manual {
				needsFreeze = true
				break
			}
		}
		if needsFreeze {
			paths = append(paths, item.path)
		}
	}
	return paths
}

func (m *backupStorage) prepare(ctx context.Context, id, job, baseline string, options backupstore.CopyOptions) (backupstore.Work, backupstore.CopyReport, error) {
	return m.prepareFrom(ctx, id, job, id, baseline, options)
}
func (m *backupStorage) prepareFrom(ctx context.Context, id, job, sourceID, baseline string, options backupstore.CopyOptions) (backupstore.Work, backupstore.CopyReport, error) {
	return m.prepareFromWithPreemptibleLease(ctx, id, job, sourceID, baseline, options, false)
}

func (m *backupStorage) prepareFromWithPreemptibleLease(ctx context.Context, id, job, sourceID, baseline string, options backupstore.CopyOptions, preemptibleLease bool) (backupstore.Work, backupstore.CopyReport, error) {
	var report backupstore.CopyReport
	if options.Capacity == nil && preBackupStorageCapacity != nil {
		options.Capacity = preBackupStorageCapacity
	}
	// 实例共用一个大 I/O 槽；队列等待期间仍可取消。
	if options.Progress != nil {
		options.Progress(backupstore.CopyReport{Phase: "waiting"})
	}
	select {
	case <-ctx.Done():
		return backupstore.Work{}, report, ctx.Err()
	case m.slot <- struct{}{}:
	}
	defer func() { <-m.slot }()
	if err := ctx.Err(); err != nil {
		return backupstore.Work{}, report, err
	}
	m.mu.Lock()
	if m.uncertain {
		m.mu.Unlock()
		return backupstore.Work{}, report, backupstore.ErrUncertain
	}
	store, err := m.stores[id], m.unavailable[id]
	m.mu.Unlock()
	if err != nil {
		return backupstore.Work{}, report, err
	}
	if store == nil {
		return backupstore.Work{}, report, backupstore.ErrInvalid
	}
	var source *backupstore.Lease
	var baselinePoint backupstore.Point
	if baseline != "" {
		sourceStore, err := m.store(sourceID)
		if err != nil {
			return backupstore.Work{}, report, err
		}
		catalog, err := sourceStore.Snapshot()
		if err != nil {
			return backupstore.Work{}, report, err
		}
		baselinePoint = catalog.Points[baseline]
		if baselinePoint.State != "normal" {
			return backupstore.Work{}, report, backupstore.ErrInvalid
		}
		if preemptibleLease {
			source, err = sourceStore.AcquirePreemptible(baseline)
		} else {
			source, err = sourceStore.Acquire(baseline)
		}
		if err != nil {
			return backupstore.Work{}, report, err
		}
		defer source.Close()
	}
	// 在持久化创建 transactions/<id>.json 和 work/<id> 前先校验最低事务余量（仅按 16 MiB / 33 inodes），
	// 防止满盘/零 inode 时 NewWork 遭遇 ENOSPC 将健康历史库标成 ErrUncertain，同时不把预热或 GC 延后门槛误加到事务创建上。
	if storePath, ok := m.storePath(id); ok {
		capFn := options.Capacity
		if capFn == nil {
			capFn = backupstore.StorageCapacity
		}
		const minTxBytes uint64 = 16 << 20
		if capInfo, capErr := capFn(storePath); capErr != nil {
			return backupstore.Work{}, report, capErr
		} else if (capInfo.BytesKnown && capInfo.Bytes < minTxBytes) || (capInfo.InodesKnown && capInfo.Inodes < 33) {
			return backupstore.Work{}, report, backupstore.ErrCapacity
		}
	}
	work, err := store.NewWork(job)
	if err != nil {
		return work, report, err
	}
	if source == nil {
		reserve := options.ReserveBytes
		if reserve == 0 {
			reserve = 16 << 20
		}
		capFn := options.Capacity
		if capFn == nil {
			capFn = backupstore.StorageCapacity
		}
		var capacity backupstore.Capacity
		capacity, err = capFn(work.Parent)
		if err == nil && (capacity.BytesKnown && capacity.Bytes < reserve || capacity.InodesKnown && capacity.Inodes < 33) {
			err = backupstore.ErrCapacity
		}
		if err == nil {
			err = os.Mkdir(work.Directory, 0700)
		}
	} else {
		if options.ImmutableSource == nil && baselinePoint.BytesKnown {
			options.ImmutableSource = &backupstore.ImmutableSourceHint{Bytes: baselinePoint.Bytes, BytesKnown: true}
		}
		report, err = backupstore.CopyTree(ctx, source.Directory, work.Directory, options)
	}
	if err != nil {
		cleanupErr := store.AbortWork(context.Background(), work.ID)
		return work, report, errors.Join(err, cleanupErr)
	}
	return work, report, nil
}
func (m *backupStorage) close() error {
	m.mu.Lock()
	stores := make([]*backupstore.Store, 0, len(m.stores))
	for _, s := range m.stores {
		stores = append(stores, s)
	}
	m.uncertain = true
	m.mu.Unlock()
	var result error
	for _, s := range stores {
		result = errors.Join(result, s.Close())
	}
	return result
}

func (app *application) recoverBackupStorage(ctx context.Context) error {
	// 运行期重入恢复前必须先全局抢占在途预热，避免旧 Storage 的预热协程与新 Storage 的 reclaimHistoryWork 并发冲突。
	releaseAllWarm, err := app.warmController().blockAndPreempt(ctx, "")
	if err != nil {
		return err
	}
	defer releaseAllWarm()

	storage := newBackupStorage(filepath.Join(app.paths.ConfigsRoot, "history-stores.json"), app.plistLimit())
	if err := storage.load(ctx); err != nil {
		_ = storage.close()
		return err
	}
	generations := app.generationRegistry()
	if err := generations.recoverExisting(); err != nil {
		_ = storage.close()
		return err
	}
	udidSet := make(map[string]struct{}, len(storage.locations.Devices)+len(storage.locations.Stores))
	for udid := range storage.locations.Devices {
		udidSet[udid] = struct{}{}
	}
	for _, loc := range storage.locations.Stores {
		udidSet[loc.UDID] = struct{}{}
	}
	udids := make([]string, 0, len(udidSet))
	for udid := range udidSet {
		udids = append(udids, udid)
	}
	sort.Strings(udids)
	app.sealingController().reset()
	app.warmController().reset()
	warmEligible := make(map[string]bool, len(udids))
	for _, udid := range udids {
		if _, hasDevice := storage.locations.Devices[udid]; hasDevice {
			if _, err := storage.reconcileHistoryLatest(udid); err != nil {
				if storage.uncertain {
					_ = storage.close()
					return err
				}
				app.warmController().setReclaimBlocked(udid, true)
				app.addErrorLog(udid, fmt.Sprintf("event=backup.history_reconcile_unavailable error=%v", err))
			} else if err := storage.reclaimHistoryWork(ctx, udid); err != nil {
				app.warmController().setReclaimBlocked(udid, true)
				app.addErrorLog(udid, fmt.Sprintf("event=backup.history_cleanup_unavailable error=%v", err))
			} else {
				app.warmController().setReclaimBlocked(udid, false)
				warmEligible[udid] = true
			}
		}
		if scan, err := storage.scanSealingWork(ctx, udid, false); err == nil {
			for _, point := range scan.Sealing {
				app.addWarnLog(udid, fmt.Sprintf("event=backup.history_sealing_work_preserved store_id=%s work_id=%s job_id=%s", point.StoreID, point.ID, point.JobID))
			}
			app.seedSealingSnapshots(udid, scan.Sealing, scan.PreservedWork)
		}
	}
	storage.warmProtected = app.isProtectedWarmWork
	app.mu.Lock()
	app.backupStorage = storage
	app.mu.Unlock()
	// 启动或重建恢复完成后，仅为完成对账与回收且具备活跃基线的设备排入闲时重热队列（loop 未启动的单元测试无副作用）。
	for _, udid := range udids {
		if !warmEligible[udid] {
			continue
		}
		if st, ok := storage.locations.Devices[udid]; ok && st.Phase == "active" && !st.CurrentDeleted && st.LatestPoint != "" {
			app.warmController().schedule(udid)
		}
	}
	app.sealingController().wake()
	for id, err := range storage.unavailable {
		app.addErrorLog("SYSTEM", fmt.Sprintf("event=backup.history_store_unavailable store_id=%s error=%v", id, err))
	}
	return nil
}
