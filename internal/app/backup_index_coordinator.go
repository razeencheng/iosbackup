package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
	"iosbackup/internal/persistence"
)

const (
	// SQLite 排序暂存目录与 CSV 写入共用 ConfigsRoot 卷：必须保留高于 PR #86 持久化事务门槛
	// （16 MiB / 33 inode）的联合余量，防止大型 Manifest.db 排序 + CSV 产出挤占持久化事务空间。
	backupIndexSQLiteTmpBaseHeadroomBytes uint64 = 32 << 20
	backupIndexSQLiteTmpMinFreeBytes      uint64 = transactionMinFreeBytes + backupIndexSQLiteTmpBaseHeadroomBytes
	backupIndexSQLiteTmpMinFreeInodes     uint64 = transactionMinFreeInodes + 32
)

// backupIndexSQLiteRequiredFreeBytes 根据 Manifest.db 实际体积计算配置卷联合空间门槛：
// 至少保留 PR #86 事务余量（16 MiB）加上 max(32 MiB, 3 * manifestBytes)（覆盖外部排序暂存与 CSV 输出）。
func backupIndexSQLiteRequiredFreeBytes(manifestBytes int64) uint64 {
	scratch := backupIndexSQLiteTmpBaseHeadroomBytes
	if manifestBytes > 0 {
		// 按 3x Manifest.db 估算外部排序暂存（~2x）+ CSV 输出（~1x），并用 uint64 防止溢出。
		mb := uint64(manifestBytes)
		estimated := mb * 3
		if estimated/3 != mb {
			estimated = ^uint64(0) - transactionMinFreeBytes
		}
		if estimated > scratch {
			scratch = estimated
		}
	}
	if scratch > ^uint64(0)-transactionMinFreeBytes {
		return ^uint64(0)
	}
	return transactionMinFreeBytes + scratch
}

type backupIndexBrief struct {
	SourceKey      string `json:"source_key"`
	Revision       string `json:"revision"`
	RefreshState   string `json:"refresh_state"`
	OverviewStatus string `json:"overview_status"`
	ListStatus     string `json:"list_status"`
}
type backupIndexJob struct {
	source    backupIndexSource
	epoch     uint64
	cancel    context.CancelFunc
	done      chan struct{}
	rerun     bool
	finishing bool
	failedErr error
	next      *backupIndexSource
	refresh   backupIndexRefresh
}
type backupIndexWrite struct {
	epoch   uint64
	deleted bool
	source  backupIndexSource
	changed bool
}
type backupIndexFresh struct {
	fingerprint        string
	overviewAt, listAt time.Time
}

// 取消后的自动重试：次数上限避免持续性故障变成忙循环，延迟让开备份收尾的瞬时持锁。
const backupIndexCancelRetryLimit = 2

const backupIndexCancelRetryDelay = 2 * time.Second

// backupIndexCancelBudget 将取消自动重试配额绑定到设备世代与来源令牌，
// 避免上一轮备份耗尽配额后影响后续新备份的自动恢复。
type backupIndexCancelBudget struct {
	epoch uint64
	token string
	used  int
}

// backupIndexPendingRetry 表示单设备当前挂起的一次延迟自动重试。
// 新请求、写入租约、设备失效或协调器关闭会立即关闭 stop，使等待协程退出。
type backupIndexPendingRetry struct {
	source backupIndexSource
	epoch  uint64
	token  string
	stop   chan struct{}
}

type backupIndexCoordinator struct {
	captures map[string]*backupIndexOnlineCapture
	// 锁序为 coordinator.mu -> store.mu / app.mu；持有 app.mu 时不得调用协调器。
	// 扫描不持有这些锁，短暂发布事务与写入准入共享此锁。
	mu             sync.Mutex
	app            *application
	store          *backupIndexStore
	jobs           map[string]*backupIndexJob
	epochs         map[string]uint64
	writes         map[string]*backupIndexWrite
	attempted      map[string]string
	cancelRetries  map[string]backupIndexCancelBudget
	pendingRetries map[string]*backupIndexPendingRetry
	cancelDelay    time.Duration
	retryAfter     func(time.Duration) (<-chan time.Time, func())
	fresh          map[string]backupIndexFresh
	states         map[string]backupIndexRefresh
	slot           chan struct{}
	wake           chan struct{}
	workers        sync.WaitGroup
	closed         bool
	resolve        func(context.Context, string) (backupIndexSource, error)
	read           func(context.Context, backupIndexSource) (backupIndexOverview, backupIndexProducer, error)
}

func (app *application) backupIndexManager() *backupIndexCoordinator {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.backupIndex == nil {
		app.backupIndex = &backupIndexCoordinator{
			app:            app,
			store:          newBackupIndexStore(filepath.Join(app.paths.ConfigsRoot, "backup-index", "v1")),
			jobs:           map[string]*backupIndexJob{},
			epochs:         map[string]uint64{},
			writes:         map[string]*backupIndexWrite{},
			attempted:      map[string]string{},
			cancelRetries:  map[string]backupIndexCancelBudget{},
			pendingRetries: map[string]*backupIndexPendingRetry{},
			cancelDelay:    backupIndexCancelRetryDelay,
			fresh:          map[string]backupIndexFresh{},
			states:         map[string]backupIndexRefresh{},
			slot:           make(chan struct{}, 1),
			wake:           make(chan struct{}),
		}
		app.backupIndex.closed = app.backupIndexClosed
		app.backupIndex.resolve = app.resolveBackupIndexSource
		app.backupIndex.read = app.readLocalBackupIndex
	}
	return app.backupIndex
}
func (app *application) backupIndexSQLiteTmpRoot() string {
	return filepath.Join(app.paths.ConfigsRoot, "backup-index", ".tmp")
}

const backupIndexSQLiteTmpPrefix = "sqlite-"

// cleanupBackupIndexTmpDir 在启动时仅清理中断遗留的 sqlite-* 暂存目录，
// 拒绝符号链接、非 sqlite-* 内容以及与 BackupsRoot 重叠的路径，防止误删持久化备份数据。
func (app *application) cleanupBackupIndexTmpDir() error {
	tmpRoot := app.backupIndexSQLiteTmpRoot()
	info, err := os.Lstat(tmpRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("unsafe backup index temp directory: %s", tmpRoot)
	}
	if pathsOverlap(tmpRoot, app.paths.BackupsRoot) {
		return fmt.Errorf("refusing to clean backup index temp directory %s overlapping backups root %s", tmpRoot, app.paths.BackupsRoot)
	}
	app.mu.RLock()
	var configuredDirs []string
	for _, cfg := range app.configs {
		if cfg != nil && cfg.BackupDirectory != "" {
			configuredDirs = append(configuredDirs, cfg.BackupDirectory)
		}
	}
	app.mu.RUnlock()
	for _, dir := range configuredDirs {
		if pathsOverlap(tmpRoot, dir) {
			return fmt.Errorf("refusing to clean backup index temp directory %s overlapping configured backup directory %s", tmpRoot, dir)
		}
	}
	root, err := os.OpenRoot(tmpRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, backupIndexSQLiteTmpPrefix) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		if err := removeTreeWithinRoot(root, name); err != nil {
			return err
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	return pathContainsOrEquals(a, b) || pathContainsOrEquals(b, a)
}

func pathContainsOrEquals(parent, child string) bool {
	if strings.TrimSpace(parent) == "" || strings.TrimSpace(child) == "" {
		return false
	}
	check := func(a, b string) bool {
		aAbs, errA := filepath.Abs(filepath.Clean(a))
		bAbs, errB := filepath.Abs(filepath.Clean(b))
		if errA != nil || errB != nil {
			return false
		}
		rel, err := filepath.Rel(aAbs, bAbs)
		if err != nil {
			return false
		}
		return rel == "." || (rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
	}
	if check(parent, child) {
		return true
	}
	pReal, errP := resolvePathForContainment(parent)
	cReal, errC := resolvePathForContainment(child)
	if errP == nil && errC == nil && check(pReal, cReal) {
		return true
	}
	return false
}

func removeTreeWithinRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		dir, err := root.Open(rel)
		if err != nil {
			return err
		}
		names, readErr := dir.Readdirnames(-1)
		closeErr := dir.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, name := range names {
			if err := removeTreeWithinRoot(root, filepath.Join(rel, name)); err != nil {
				return err
			}
		}
	}
	return root.Remove(rel)
}

// prepareBackupIndexSQLiteTmpDir 准备位于 ConfigsRoot/backup-index/.tmp 的单次私有暂存目录，
// 按 Manifest.db 实际体积核查配置卷联合剩余空间与 inode，避免排序暂存与 CSV 输出挤占 PR #86 预留的 16 MiB / 33 inode。
func (app *application) prepareBackupIndexSQLiteTmpDir(manifestBytes int64) (string, func(), error) {
	indexBase := filepath.Join(app.paths.ConfigsRoot, "backup-index")
	tmpRoot := app.backupIndexSQLiteTmpRoot()
	if err := persistence.EnsurePrivateDirectory(indexBase); err != nil {
		return "", nil, indexReadError(i18n.BackupIndexRefreshFailed, err, err)
	}
	if err := persistence.EnsurePrivateDirectory(tmpRoot); err != nil {
		return "", nil, indexReadError(i18n.BackupIndexRefreshFailed, err, err)
	}
	capFn := app.backupIndexTmpCapacity
	if capFn == nil {
		capFn = backupstore.StorageCapacity
	}
	requiredBytes := backupIndexSQLiteRequiredFreeBytes(manifestBytes)
	capInfo, capErr := capFn(tmpRoot)
	if capErr != nil || !capInfo.BytesKnown || capInfo.Bytes < requiredBytes || (capInfo.InodesKnown && capInfo.Inodes < backupIndexSQLiteTmpMinFreeInodes) {
		detail := capErr
		if detail == nil {
			detail = fmt.Errorf("insufficient headroom on configs volume for backup index temp dir (free_bytes=%d required_bytes=%d manifest_bytes=%d free_inodes=%d min_inodes=%d)", capInfo.Bytes, requiredBytes, manifestBytes, capInfo.Inodes, backupIndexSQLiteTmpMinFreeInodes)
		}
		return "", nil, indexReadError(i18n.BackupIndexRefreshFailed, backupstore.ErrCapacity, detail)
	}
	runDir, err := os.MkdirTemp(tmpRoot, backupIndexSQLiteTmpPrefix+"*")
	if err != nil {
		return "", nil, indexReadError(i18n.BackupIndexRefreshFailed, err, err)
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		_ = os.RemoveAll(runDir)
		return "", nil, indexReadError(i18n.BackupIndexRefreshFailed, err, err)
	}
	cleanup := func() {
		_ = os.RemoveAll(runDir)
	}
	return runDir, cleanup, nil
}

func (app *application) readLocalBackupIndex(ctx context.Context, src backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
	overview, overviewErr := app.plistLimit().readBackupIndexOverview(ctx, src, nil)
	produce := func(emit func([]string) error) error {
		// 延迟至确认未加密、来源稳定且 SQLite 头校验通过后才准备暂存目录并检查容量，
		// 避免低空间时把已加密/损坏/缺失的备份错误归类为 api.backup_index_refresh_failed。
		_, err := streamLocalBackupIndexWithTmpDir(ctx, src, overview.Encrypted, app.manifestRows, app.prepareBackupIndexSQLiteTmpDir, func(r backupIndexRecord) error {
			return emit([]string{r.FileID, r.Domain, r.RelativePath, strconv.Itoa(r.Flags)})
		})
		return err
	}
	return overview, produce, overviewErr
}
func (m *backupIndexCoordinator) signalUnsafe() { close(m.wake); m.wake = make(chan struct{}) }
func (app *application) wakeBackupIndex() {
	app.mu.RLock()
	m := app.backupIndex
	app.mu.RUnlock()
	if m != nil {
		m.mu.Lock()
		m.signalUnsafe()
		m.mu.Unlock()
	}
}
func (m *backupIndexCoordinator) setBriefUnsafe(src backupIndexSource, revision string, refresh backupIndexRefresh, overview, list string) {
	m.app.mu.Lock()
	if m.app.backupIndexStatuses == nil {
		m.app.backupIndexStatuses = map[string]backupIndexBrief{}
	}
	m.app.backupIndexStatuses[src.UDID] = backupIndexBrief{SourceKey: src.Key, Revision: revision, RefreshState: refresh.State, OverviewStatus: overview, ListStatus: list}
	m.app.mu.Unlock()
}
func (m *backupIndexCoordinator) rootContext() context.Context {
	if m.app != nil && m.app.rootCtx != nil {
		return m.app.rootCtx
	}
	return context.Background()
}
func (m *backupIndexCoordinator) cancelPendingRetryUnsafe(udid string) {
	if p := m.pendingRetries[udid]; p != nil {
		delete(m.pendingRetries, udid)
		close(p.stop)
	}
}
func (m *backupIndexCoordinator) cancelRetryBudgetAvailableUnsafe(key string, epoch uint64, token string) bool {
	b := m.cancelRetries[key]
	if b.epoch != epoch || b.token != token {
		return true
	}
	return b.used < backupIndexCancelRetryLimit
}
func (m *backupIndexCoordinator) startJobUnsafe(src backupIndexSource) (context.Context, *backupIndexJob) {
	m.attempted[src.Key] = backupIndexAttemptToken(src)
	ctx, cancel := context.WithTimeout(m.rootContext(), 15*time.Minute)
	revision, _ := newBackupIndexRevision()
	job := &backupIndexJob{source: src, epoch: m.epochs[src.UDID], cancel: cancel, done: make(chan struct{}), refresh: backupIndexRefresh{State: "queued", Revision: revision, LastAttemptAt: m.app.nowTime()}}
	m.jobs[src.UDID] = job
	m.states[src.Key] = job.refresh
	m.setBriefUnsafe(src, revision, job.refresh, "", "")
	m.workers.Add(1)
	return ctx, job
}
func (m *backupIndexCoordinator) notifyJobQueued(udid string) {
	m.app.addInfoLog(udid, "event=backup_index.queued")
	m.app.broadcastStatus()
}
func (m *backupIndexCoordinator) request(src backupIndexSource, force bool) bool {
	if src.Key == "" {
		return false
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}
	if force {
		delete(m.cancelRetries, src.Key)
	}
	if job := m.jobs[src.UDID]; job != nil {
		if job.source.Key != src.Key {
			m.cancelPendingRetryUnsafe(src.UDID)
			job.next = &src
			job.cancel()
		} else if force || job.finishing {
			m.cancelPendingRetryUnsafe(src.UDID)
			job.rerun = true
		}
		m.mu.Unlock()
		return true
	}
	if !force && m.attempted[src.Key] == backupIndexAttemptToken(src) {
		m.mu.Unlock()
		return false
	}
	m.cancelPendingRetryUnsafe(src.UDID)
	ctx, job := m.startJobUnsafe(src)
	m.mu.Unlock()
	m.notifyJobQueued(src.UDID)
	go m.run(ctx, job)
	return true
}
func (m *backupIndexCoordinator) run(ctx context.Context, j *backupIndexJob) {
	defer m.workers.Done()
	defer j.cancel()
	defer func() {
		m.mu.Lock()
		next := j.next
		rerun := j.rerun && !m.closed && m.epochs[j.source.UDID] == j.epoch && m.writes[j.source.UDID] == nil
		failedErr := j.failedErr
		var pending *backupIndexPendingRetry
		var delay time.Duration
		var waitFn func(time.Duration) (<-chan time.Time, func())
		if failedErr != nil {
			cancelled := errors.Is(failedErr, context.Canceled)
			token := backupIndexAttemptToken(j.source)
			superseded := m.closed ||
				m.jobs[j.source.UDID] != j ||
				m.epochs[j.source.UDID] != j.epoch ||
				m.writes[j.source.UDID] != nil ||
				next != nil ||
				rerun ||
				!m.configMatchesUnsafe(j.source)
			if cancelled && !superseded && m.cancelRetryBudgetAvailableUnsafe(j.source.Key, j.epoch, token) {
				m.cancelPendingRetryUnsafe(j.source.UDID)
				pending = &backupIndexPendingRetry{
					source: j.source,
					epoch:  j.epoch,
					token:  token,
					stop:   make(chan struct{}),
				}
				if m.pendingRetries == nil {
					m.pendingRetries = map[string]*backupIndexPendingRetry{}
				}
				m.pendingRetries[j.source.UDID] = pending
				m.workers.Add(1)
				delay = m.cancelDelay
				if delay <= 0 {
					delay = backupIndexCancelRetryDelay
				}
				waitFn = m.retryAfter
			}
		}
		m.mu.Unlock()
		if failedErr != nil {
			m.app.addWarnLog(j.source.UDID, "event=backup_index.cancelled reason="+backupIndexErrorCode(failedErr)+fmt.Sprintf(" retry=%t detail=%v", pending != nil, failedErr))
			m.app.broadcastStatus()
		}
		// 日志与状态广播完成后再删除 m.jobs[udid]，避免等待任务结束的调用方先看到
		// m.jobs[udid]==nil 却尚未落盘取消日志，同时复查收尾窗口内新到达的请求。
		m.mu.Lock()
		if j.next != nil {
			next = j.next
		}
		if j.rerun && !m.closed && m.epochs[j.source.UDID] == j.epoch && m.writes[j.source.UDID] == nil {
			rerun = true
		}
		startPending := false
		if pending != nil {
			if m.pendingRetries[j.source.UDID] == pending && next == nil && !rerun && !m.closed {
				startPending = true
			} else {
				if m.pendingRetries[j.source.UDID] == pending {
					m.cancelPendingRetryUnsafe(j.source.UDID)
				}
				m.workers.Done()
			}
		}
		if m.jobs[j.source.UDID] == j {
			delete(m.jobs, j.source.UDID)
		}
		m.signalUnsafe()
		m.mu.Unlock()
		if startPending {
			go m.runPendingRetry(pending, delay, waitFn)
		}
		close(j.done)
		if next != nil {
			m.request(*next, true)
		} else if rerun {
			m.request(j.source, true)
		}
	}()
	// 先等待设备写入释放，再竞争实例的单扫描槽；无需连接服务准入。
	for {
		m.mu.Lock()
		m.app.mu.RLock()
		busy := m.app.backupInProgress[j.source.UDID] || m.app.checkInProgress[j.source.UDID]
		m.app.mu.RUnlock()
		wake := m.wake
		m.mu.Unlock()
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			m.finishFailed(j, ctx.Err())
			return
		case <-wake:
		}
	}
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-ctx.Done():
		m.finishFailed(j, ctx.Err())
		return
	}
	m.mu.Lock()
	if reason := m.invalidReasonUnsafe(j); reason != "" {
		m.mu.Unlock()
		m.finishFailed(j, fmt.Errorf("%w (%s)", context.Canceled, reason))
		return
	}
	j.refresh.State = "running"
	m.states[j.source.Key] = j.refresh
	m.setBriefUnsafe(j.source, j.refresh.Revision, j.refresh, "", "")
	m.mu.Unlock()
	m.app.addInfoLog(j.source.UDID, "event=backup_index.started")
	m.app.broadcastStatus()
	resolve := m.resolve
	if resolve == nil {
		resolve = m.app.resolveBackupIndexSource
	}
	src, sourceErr := resolve(ctx, j.source.UDID)
	if src.Key != j.source.Key {
		if sourceErr != nil {
			// 来源暂时不可解析（如历史存储状态过渡）。保留原始原因，
			// 否则日志只剩 "cancelled"，无法与真正的取消区分。
			m.finishFailed(j, fmt.Errorf("%w (source: %v)", context.Canceled, sourceErr))
		} else {
			// 配置路径已切换为另一来源，不再把旧来源视作瞬时不可解析。
			m.finishFailed(j, fmt.Errorf("%w (source_changed)", context.Canceled))
		}
		return
	}
	src.Epoch = j.epoch
	overview := backupIndexOverview{Status: "unavailable", Freshness: "unknown", MessageCode: backupIndexErrorCode(sourceErr)}
	var produce backupIndexProducer
	overviewErr := sourceErr
	if sourceErr == nil {
		overview, produce, overviewErr = m.read(ctx, src)
	} else if errors.Is(sourceErr, errBackupIndexMissing) {
		overview.Status = "missing"
	}
	var candidate *backupIndexCandidate
	listErr := sourceErr
	if produce != nil {
		candidate, listErr = m.store.prepare(ctx, src, "manifest-v1", produce)
	} else if listErr == nil {
		listErr = overviewErr
	}
	defer func() {
		if candidate != nil {
			candidate.discard()
		}
	}()
	if ctx.Err() != nil {
		m.finishFailed(j, ctx.Err())
		return
	}
	// 对本地工具读取的来源作结束指纹检查；来源暂失时仅合并历史失败状态。
	if sourceErr == nil {
		fingerprint, err := backupIndexSourceFingerprint(ctx, src)
		if err != nil || fingerprint != src.Fingerprint {
			if ctx.Err() != nil {
				m.finishFailed(j, ctx.Err())
				return
			}
			if errors.Is(err, context.Canceled) {
				m.finishFailed(j, err)
				return
			}
			m.finishFailed(j, errBackupIndexUnavailable)
			return
		}
	}
	m.mu.Lock()
	if reason := m.invalidReasonUnsafe(j); reason != "" {
		m.mu.Unlock()
		m.finishFailed(j, fmt.Errorf("%w (%s)", context.Canceled, reason))
		return
	}
	// 当前配置检查在同一准入临界区内；路径切换不能接收迟到结果。
	if !m.configMatchesUnsafe(src) {
		m.mu.Unlock()
		m.finishFailed(j, fmt.Errorf("%w (config_changed)", context.Canceled))
		return
	}
	result, publishErr := m.store.publish(src, overview, candidate, listErr)
	err := errors.Join(overviewErr, listErr, publishErr)
	refresh := j.refresh
	refresh.State = "idle"
	if err != nil {
		refresh.State = "failed"
		refresh.MessageCode = backupIndexErrorCode(err)
	}
	delete(m.cancelRetries, src.Key)
	if publishErr == nil {
		fresh := backupIndexFresh{fingerprint: src.Fingerprint}
		if overviewErr == nil && overview.Status == "available" {
			fresh.overviewAt = result.Overview.ReadAt
		}
		if listErr == nil && candidate != nil {
			fresh.listAt = result.FileList.ReadAt
		}
		m.fresh[src.Key] = fresh
	}
	m.states[src.Key] = refresh
	_ = m.store.saveRefresh(src, refresh)
	m.setBriefUnsafe(src, result.Revision, refresh, result.Overview.Status, result.FileList.Status)
	m.mu.Unlock()
	if err != nil {
		m.app.addWarnLog(src.UDID, "event=backup_index.failed reason="+backupIndexErrorCode(err))
	} else {
		m.app.addInfoLog(src.UDID, "event=backup_index.completed")
	}
	m.app.broadcastStatus()
}
func (m *backupIndexCoordinator) invalidReasonUnsafe(j *backupIndexJob) string {
	switch {
	case m.closed:
		return "closed"
	case m.jobs[j.source.UDID] != j:
		return "job_replaced"
	case m.epochs[j.source.UDID] != j.epoch:
		return "epoch_changed"
	case m.writes[j.source.UDID] != nil:
		return "write_lease"
	}
	m.app.mu.RLock()
	defer m.app.mu.RUnlock()
	switch {
	case m.app.backupInProgress[j.source.UDID]:
		return "backup_in_progress"
	case m.app.checkInProgress[j.source.UDID]:
		return "check_in_progress"
	case m.app.deviceRemovalBlockedUnsafe(j.source.UDID) != nil:
		return "device_removed"
	default:
		return ""
	}
}
func (m *backupIndexCoordinator) validUnsafe(j *backupIndexJob) bool {
	return m.invalidReasonUnsafe(j) == ""
}
func (m *backupIndexCoordinator) configMatchesUnsafe(src backupIndexSource) bool {
	m.app.mu.RLock()
	defer m.app.mu.RUnlock()
	if m.app.deviceRemovalBlockedUnsafe(src.UDID) != nil {
		return false
	}
	if m.app.configs[src.UDID] == nil && m.app.devices[src.UDID] == nil {
		return false
	}
	root := m.app.paths.BackupsRoot
	if cfg := m.app.configs[src.UDID]; cfg != nil && cfg.BackupDirectory != "" {
		root = cfg.BackupDirectory
	}
	absolute, err := filepath.Abs(root)
	return err == nil && indexDigest(filepath.Clean(absolute)+"\x00"+src.UDID) == src.Key
}
func (m *backupIndexCoordinator) finishFailed(j *backupIndexJob, err error) {
	m.mu.Lock()
	// 取消不是「这次来源已经扫过」的结论：无论是来源瞬时不可解析、被只读校验/解包
	// 打断，还是被后续失败的备份抢占，未发布结果的取消都不应留下已尝试标记，
	// 否则之后同一来源的普通 GET 请求会被去重挡回，文件列表永久停在空状态。
	// 真正移除 m.jobs[udid]、广播状态与拉起延迟重试在 run 的 defer 中原子收尾，
	// 避免普通 GET 在旧任务退出前取消重试却不接手扫描。
	j.finishing = true
	j.failedErr = err
	cancelled := errors.Is(err, context.Canceled)
	token := backupIndexAttemptToken(j.source)
	if cancelled && m.attempted[j.source.Key] == token {
		delete(m.attempted, j.source.Key)
	}
	if !cancelled {
		delete(m.cancelRetries, j.source.Key)
		m.cancelPendingRetryUnsafe(j.source.UDID)
	}
	if m.jobs[j.source.UDID] == j && m.epochs[j.source.UDID] == j.epoch {
		refresh := j.refresh
		refresh.State = "failed"
		refresh.MessageCode = backupIndexErrorCode(err)
		if cancelled {
			refresh.State = "idle"
		}
		m.states[j.source.Key] = refresh
		_ = m.store.saveRefresh(j.source, refresh)
		m.setBriefUnsafe(j.source, refresh.Revision, refresh, "", "")
	}
	m.mu.Unlock()
}

// runPendingRetry 为「未被取代」的取消执行有限次短延迟自动重试。
// 所有资格检查、配额扣减与任务入队均在同一临界区内完成，避免与普通 GET、
// 目录切换、写入租约或协调器关闭产生竞态。
func (m *backupIndexCoordinator) runPendingRetry(p *backupIndexPendingRetry, delay time.Duration, waitFn func(time.Duration) (<-chan time.Time, func())) {
	defer m.workers.Done()
	rootCtx := m.rootContext()
	var ch <-chan time.Time
	var stopTimer func()
	if waitFn != nil {
		ch, stopTimer = waitFn(delay)
	} else {
		timer := time.NewTimer(delay)
		ch = timer.C
		stopTimer = func() { timer.Stop() }
	}
	defer stopTimer()
	select {
	case <-ch:
	case <-p.stop:
		return
	case <-rootCtx.Done():
		m.mu.Lock()
		if m.pendingRetries[p.source.UDID] == p {
			delete(m.pendingRetries, p.source.UDID)
		}
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	if m.pendingRetries[p.source.UDID] != p {
		m.mu.Unlock()
		return
	}
	delete(m.pendingRetries, p.source.UDID)
	if m.closed ||
		m.epochs[p.source.UDID] != p.epoch ||
		m.writes[p.source.UDID] != nil ||
		m.jobs[p.source.UDID] != nil ||
		m.attempted[p.source.Key] != "" ||
		!m.configMatchesUnsafe(p.source) ||
		!m.cancelRetryBudgetAvailableUnsafe(p.source.Key, p.epoch, p.token) {
		m.mu.Unlock()
		return
	}
	if m.cancelRetries == nil {
		m.cancelRetries = map[string]backupIndexCancelBudget{}
	}
	b := m.cancelRetries[p.source.Key]
	if b.epoch != p.epoch || b.token != p.token {
		b = backupIndexCancelBudget{epoch: p.epoch, token: p.token}
	}
	b.used++
	m.cancelRetries[p.source.Key] = b
	ctx, job := m.startJobUnsafe(p.source)
	m.mu.Unlock()
	m.notifyJobQueued(p.source.UDID)
	go m.run(ctx, job)
}
func (m *backupIndexCoordinator) snapshot(src backupIndexSource, sourceErr error) (backupIndexSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result, err := m.store.load(src)
	if err != nil {
		result = emptyBackupIndexSnapshot(src.Key)
		if !errors.Is(err, os.ErrNotExist) {
			result.Overview.Status = "unavailable"
			result.Overview.MessageCode = i18n.BackupIndexCacheInvalid
		}
	}
	// 根目录可访问且备份目录确实不存在时，不再展示遗留缓存；挂载不可用仍保留历史。
	if errors.Is(sourceErr, errBackupIndexMissing) {
		result = emptyBackupIndexSnapshot(src.Key)
		result.Overview.MessageCode = i18n.BackupIndexMissing
		result.FileList.MessageCode = i18n.BackupIndexMissing
	}
	if sourceErr != nil {
		if result.Overview.Status == "available" {
			result.Overview.Freshness = "stale"
		} else if !errors.Is(sourceErr, errBackupIndexMissing) {
			result.Overview.Status = "unavailable"
		}
		result.Overview.MessageCode = backupIndexErrorCode(sourceErr)
		result.Overview.PlistFile, result.Overview.PlistLimitMiB = "", 0
		if result.FileList.Complete {
			result.FileList.Freshness = "stale"
		}
	} else if fresh, ok := m.fresh[src.Key]; ok && fresh.fingerprint == src.Fingerprint {
		if !fresh.overviewAt.IsZero() && fresh.overviewAt.Equal(result.Overview.ReadAt) {
			result.Overview.Freshness = "current"
		}
		if !fresh.listAt.IsZero() && fresh.listAt.Equal(result.FileList.ReadAt) {
			result.FileList.Freshness = "current"
		}
	}
	if state, ok := m.states[src.Key]; ok {
		result.Refresh = state
	}
	m.app.mu.RLock()
	if cfg := m.app.configs[src.UDID]; cfg != nil {
		result.LastBackupAt = m.app.formatTimestamp(cfg.LastBackup)
	}
	m.app.mu.RUnlock()
	return result, nil
}

// beginBackupIndexWrite 在调用者已预留 backupInProgress 后执行，等待发生在全局锁外。
func (app *application) beginBackupIndexWrite(udid, root string, changed bool) *backupIndexWrite {
	app.invalidateCurrentBackupSizeWait(udid)
	if root == "" {
		root = app.paths.BackupsRoot
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	src := backupIndexSource{UDID: udid, Directory: filepath.Join(absolute, udid), Key: indexDigest(filepath.Clean(absolute) + "\x00" + udid)}
	m := app.backupIndexManager()
	m.mu.Lock()
	m.epochs[udid]++
	lease := &backupIndexWrite{source: src, changed: changed, epoch: m.epochs[udid]}
	m.writes[udid] = lease
	delete(m.fresh, src.Key)
	delete(m.attempted, src.Key)
	delete(m.cancelRetries, src.Key)
	m.cancelPendingRetryUnsafe(udid)
	m.states[src.Key] = backupIndexRefresh{State: "idle"}
	revision, _ := newBackupIndexRevision()
	m.setBriefUnsafe(src, revision, m.states[src.Key], "", "")
	var onlineDone <-chan struct{}
	if c := m.captures[udid]; c != nil {
		c.cancel()
		onlineDone = c.done
	}
	var done <-chan struct{}
	if j := m.jobs[udid]; j != nil {
		j.rerun = false
		j.cancel()
		done = j.done
	}
	m.signalUnsafe()
	m.mu.Unlock()
	if done != nil {
		<-done
	}
	if onlineDone != nil {
		<-onlineDone
	}
	if changed {
		app.mu.Lock()
		if check, ok := app.backupCheckResults[udid]; ok {
			check.Freshness = "stale"
			app.backupCheckResults[udid] = check
		}
		app.mu.Unlock()
		if app.backupJobRecords != nil {
			app.backupJobRecords.staleChecks(udid)
		}
		if err := m.store.invalidate(src, false); err != nil {
			app.addWarnLog(udid, "event=backup_index.invalidate_failed reason=cache_write_failed")
		}
	}
	return lease
}

// lockBackupIndexFinish 与写入准入保持同一锁序；返回时协调器锁仍由调用方持有。
func (app *application) lockBackupIndexFinish() *backupIndexCoordinator {
	app.mu.RLock()
	m := app.backupIndex
	app.mu.RUnlock()
	if m != nil {
		m.mu.Lock()
	}
	return m
}
func (m *backupIndexCoordinator) releaseWriteUnsafe(udid string) *backupIndexWrite {
	lease := m.writes[udid]
	delete(m.writes, udid)
	m.signalUnsafe()
	return lease
}
func (app *application) afterBackupIndexWrite(m *backupIndexCoordinator, lease *backupIndexWrite, success bool) {
	if m == nil || lease == nil || !success || lease.deleted {
		return
	}
	src, _ := app.resolveBackupIndexSource(app.rootCtx, lease.source.UDID)
	if src.Key != lease.source.Key {
		return
	}
	m.mu.Lock()
	same := m.epochs[src.UDID] == lease.epoch && !m.closed
	m.mu.Unlock()
	if same {
		m.request(src, true)
	}
}

// 供显式本地操作完成路径使用；正常备份在 finishBackupJob 中同步释放占用。
func (app *application) finishBackupIndexWrite(udid string, success, deleted bool) {
	if deleted {
		app.markBackupIndexDeleted(udid)
		return
	}
	m := app.lockBackupIndexFinish()
	if m == nil {
		return
	}
	lease := m.releaseWriteUnsafe(udid)
	m.mu.Unlock()
	app.afterBackupIndexWrite(m, lease, success)
}
func (app *application) markBackupIndexDeleted(udid string) {
	m := app.lockBackupIndexFinish()
	if m == nil {
		return
	}
	defer m.mu.Unlock()
	lease := m.writes[udid]
	if lease == nil {
		return
	}
	lease.deleted = true
	if err := m.store.invalidate(lease.source, true); err != nil {
		app.addWarnLog(udid, "event=backup_index.invalidate_failed reason=delete_marker_write_failed")
	}
	delete(m.fresh, lease.source.Key)
	delete(m.attempted, lease.source.Key)
	delete(m.cancelRetries, lease.source.Key)
	m.cancelPendingRetryUnsafe(udid)
	m.states[lease.source.Key] = backupIndexRefresh{State: "idle"}
	m.setBriefUnsafe(lease.source, "", m.states[lease.source.Key], "missing", "missing")
}
func backupIndexAttemptToken(src backupIndexSource) string {
	return "v1:" + src.Identity + ":" + src.Fingerprint
}
func (app *application) invalidateBackupIndexDevice(udid string) {
	app.invalidateCurrentBackupSize(udid)
	app.mu.Lock()
	if check, ok := app.backupCheckResults[udid]; ok {
		check.Freshness = "stale"
		app.backupCheckResults[udid] = check
	}
	app.mu.Unlock()
	if app.backupJobRecords != nil {
		app.backupJobRecords.staleChecks(udid)
	}
	app.mu.RLock()
	m := app.backupIndex
	app.mu.RUnlock()
	if m == nil {
		return
	}
	m.mu.Lock()
	m.epochs[udid]++
	m.cancelPendingRetryUnsafe(udid)
	if c := m.captures[udid]; c != nil {
		c.cancel()
	}
	if j := m.jobs[udid]; j != nil {
		j.rerun = false
		j.cancel()
	}
	m.signalUnsafe()
	m.mu.Unlock()
	app.mu.Lock()
	delete(app.backupIndexStatuses, udid)
	app.mu.Unlock()
}
func (m *backupIndexCoordinator) close() {
	m.mu.Lock()
	m.closed = true
	m.app.mu.RLock()
	for _, check := range m.app.backupChecks {
		check.cancel()
	}
	m.app.mu.RUnlock()
	for _, j := range m.jobs {
		j.cancel()
	}
	for _, c := range m.captures {
		c.cancel()
	}
	for udid := range m.pendingRetries {
		m.cancelPendingRetryUnsafe(udid)
	}
	m.signalUnsafe()
	m.mu.Unlock()
	m.workers.Wait()
}
func (app *application) closeBackupIndex() {
	app.closeHistoryHTTP()
	app.mu.Lock()
	app.backupIndexClosed = true
	m := app.backupIndex
	app.mu.Unlock()
	if m != nil {
		m.close()
	}
}
