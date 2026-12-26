package backupstore

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"iosbackup/internal/persistence"
)

type transaction struct {
	ExplicitDelete bool   `json:"explicit_delete,omitempty"`
	Previous       *Point `json:"previous,omitempty"`
	SourceStamp    string `json:"source_stamp,omitempty"`
	Schema         int    `json:"schema"`
	ID             string `json:"id"`
	StoreID        string `json:"store_id"`
	JobID          string `json:"job_id"`
	Phase          string `json:"phase"` // work | sealing | ready | deleting
	Point          *Point `json:"point,omitempty"`
	Revision       uint64 `json:"revision,omitempty"`
}

func (s *Store) readTransaction(id string) (transaction, error) {
	var tx transaction
	if !ValidID(id) {
		return tx, ErrInvalid
	}
	if err := s.readJSON(filepath.Join("transactions", id+".json"), &tx); err != nil {
		return tx, err
	}
	if tx.Schema != 1 || tx.ID != id || tx.StoreID != s.identity.ID || !jobPattern.MatchString(tx.JobID) {
		return tx, ErrInvalid
	}
	switch tx.Phase {
	case "work":
		if tx.Point != nil {
			return tx, ErrInvalid
		}
	case "metadata":
		if tx.Previous == nil || tx.Point == nil || tx.Revision == 0 || tx.Revision == math.MaxUint64 || tx.Previous.Validate(s.identity) != nil || tx.Point.Validate(s.identity) != nil || tx.Point.ID != id {
			return tx, ErrInvalid
		}
		a, b := *tx.Previous, *tx.Point
		a.Pinned, a.Manual, a.Review = b.Pinned, b.Manual, b.Review
		a.ReviewAttempt = b.ReviewAttempt
		if a != b {
			return tx, ErrInvalid
		}
	case "sealing", "ready", "deleting":
		if tx.Point == nil || tx.Point.ID != id || tx.Point.Validate(s.identity) != nil {
			return tx, ErrInvalid
		}
	default:
		return tx, ErrInvalid
	}
	return tx, nil
}
func (s *Store) saveTransaction(tx transaction) error {
	return s.writeJSON(filepath.Join("transactions", tx.ID+".json"), tx)
}
func (s *Store) NewWork(jobID string) (Work, error) {
	return s.newWork(jobID, false)
}

func (s *Store) newWork(jobID string, probeOnly bool) (Work, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkReady(); err != nil {
		return Work{}, err
	}
	if !jobPattern.MatchString(jobID) {
		return Work{}, ErrInvalid
	}
	id, err := NewID()
	if err != nil {
		return Work{}, err
	}
	tx := transaction{Schema: 1, ID: id, StoreID: s.identity.ID, JobID: jobID, Phase: "work"}
	if err = s.saveTransaction(tx); err != nil {
		// 可选的预热探测仅在明确确认事务文件未发布（Lstat 返回 ENOENT）且失败为 EACCES/EPERM/EROFS 时，
		// 才跳过 uncertainError；若 rename 已成功但父目录 Sync 失败，事务文件已落盘，仍须按事务契约标为 ErrUncertain。
		if probeOnly && isPermissionOrReadOnlyErr(err) {
			if _, statErr := s.root.Lstat(filepath.Join("transactions", id+".json")); errors.Is(statErr, os.ErrNotExist) {
				return Work{}, err
			}
		}
		return Work{}, s.uncertainError(err)
	}
	if err = s.root.Mkdir(filepath.Join("work", id), 0700); err != nil {
		return Work{}, s.uncertainError(err)
	}
	if err = s.syncDirs("work"); err != nil {
		return Work{}, s.uncertainError(err)
	}
	parent := filepath.Join(s.path, "work", id)
	return Work{ID: id, Parent: parent, Directory: filepath.Join(parent, s.identity.UDID)}, nil
}

func isPermissionOrReadOnlyErr(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EROFS)
}

// probeWritableForClone 在创建写事务前对 transactions 与 work 目录执行非破坏性写权限探测，
// 遇 EACCES/EROFS 直接返回错误而不触发 s.uncertainError。
func (s *Store) probeWritableForClone() error {
	s.opMu.RLock()
	defer s.opMu.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkReady(); err != nil {
		return err
	}
	for _, sub := range []string{"transactions", "work"} {
		info, err := s.root.Lstat(sub)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrUnsafe
		}
		if err := probeDirWritable(filepath.Join(s.path, sub)); err != nil {
			return err
		}
	}
	return nil
}

// ProbeClone 在独立事务 work/<id> 内检测目标库所在卷是否支持安全 Reflink 克隆。
// 全程受 transactions/<id>.json 跟踪，任意时刻崩溃或降级回 v1.6.1 均可由 Recover + reclaimHistoryWork 自动清理，绝不留下未跟踪文件。
func (s *Store) ProbeClone(ctx context.Context) (supported bool, retErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := s.probeWritableForClone(); err != nil {
		return false, err
	}
	work, err := s.newWork("warm-probe", true)
	if err != nil {
		return false, err
	}
	defer func() {
		if abortErr := s.AbortWork(context.WithoutCancel(ctx), work.ID); abortErr != nil {
			supported = false
			retErr = errors.Join(retErr, abortErr)
		}
	}()
	return SupportsClone(work.Parent)
}

// RebindWorkJob 原子改绑仍处于 work 阶段的事务 JobID（例如热工作副本被真实备份任务认领时）。
// 仅修改合法的 job_id 字段，不改变磁盘 schema，保持与既有版本完全兼容。
func (s *Store) RebindWorkJob(workID, newJobID string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkReady(); err != nil {
		return err
	}
	if !ValidID(workID) || !jobPattern.MatchString(newJobID) {
		return ErrInvalid
	}
	tx, err := s.readTransaction(workID)
	if err != nil {
		return err
	}
	if tx.Phase != "work" || tx.ExplicitDelete {
		return ErrConflict
	}
	if _, ok := s.catalog.Points[workID]; ok {
		return ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", workID)); !errors.Is(err, os.ErrNotExist) {
		return s.uncertainError(err)
	}
	if _, err = s.root.Lstat(filepath.Join("descriptors", workID+".json")); !errors.Is(err, os.ErrNotExist) {
		return s.uncertainError(err)
	}
	writer, err := s.lockWork(workID, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer writer.Close()
	if err = s.checkObjectShape(filepath.Join("work", workID)); err != nil {
		return err
	}
	tx.JobID = newJobID
	if err = s.saveTransaction(tx); err != nil {
		return s.uncertainError(err)
	}
	if err = s.syncDirs("transactions"); err != nil {
		return s.uncertainError(err)
	}
	return nil
}
func (s *Store) prepareCommitPoint(workID, jobID string, point Point) Point {
	point.ID, point.StoreID, point.UDID, point.JobID = workID, s.identity.ID, s.identity.UDID, jobID
	point.CompletedAt = point.CompletedAt.UTC()
	point.Generation.CreatedAt = point.Generation.CreatedAt.UTC()
	point.Check.CheckedAt = point.Check.CheckedAt.UTC()
	point.CommittedAt = time.Now().UTC()
	point.Bytes, point.BytesKnown = 0, false
	return point
}

// StageSealing 在设备传输完成后尽早落盘 sealing 意图，保护副本不被快检、代际失败或重启清理误删。
func (s *Store) StageSealing(workID string, point Point) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkReady(); err != nil {
		return err
	}
	tx, err := s.readTransaction(workID)
	if err != nil {
		return err
	}
	if tx.Phase != "work" || tx.ExplicitDelete {
		return ErrConflict
	}
	if _, ok := s.catalog.Points[workID]; ok {
		return ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", workID)); !errors.Is(err, os.ErrNotExist) {
		return s.uncertainError(err)
	}
	if _, err = s.root.Lstat(filepath.Join("descriptors", workID+".json")); !errors.Is(err, os.ErrNotExist) {
		return s.uncertainError(err)
	}
	writer, err := s.lockWork(workID, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer writer.Close()
	if err = s.checkObjectShape(filepath.Join("work", workID)); err != nil {
		return err
	}
	point = s.prepareCommitPoint(workID, tx.JobID, point)
	if err = point.Validate(s.identity); err != nil {
		return err
	}
	tx.Point = &point
	tx.Phase = "sealing"
	if err = s.stage("sealing", func() error { return s.saveTransaction(tx) }); err != nil {
		return s.uncertainError(err)
	}
	return nil
}

func (s *Store) storeBaseMount() (string, error) {
	var baseMount string
	for _, dir := range []string{".", "work", "objects"} {
		info, err := s.root.Lstat(dir)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", ErrUnsafe
		}
		f, err := s.root.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return "", err
		}
		actual, statErr := f.Stat()
		if statErr != nil || !os.SameFile(info, actual) || !actual.IsDir() {
			_ = f.Close()
			if statErr != nil {
				return "", statErr
			}
			return "", ErrChanged
		}
		mount, mErr := mountIdentity(f)
		_ = f.Close()
		if mErr != nil {
			return "", mErr
		}
		if baseMount == "" {
			baseMount = mount
		} else if mount != baseMount {
			return "", ErrUnsafe
		}
	}
	return baseMount, nil
}

func (s *Store) Commit(ctx context.Context, workID string, point Point) (Point, error) {
	return s.CommitWithOptions(ctx, workID, point, CommitOptions{})
}

func (s *Store) CommitWithOptions(ctx context.Context, workID string, point Point, opts CommitOptions) (Point, error) {
	return s.commitInternal(ctx, workID, point, ResumePatch{}, false, opts)
}

// ResumeCommit 从既有 phase=="sealing" 事务重入完成提交；仅允许更新 patch 指定字段，
// 不可变身份、完成时间与周期均继承原事务，并拒绝已标记为 sync_writeback_failed 的可疑副本。
func (s *Store) ResumeCommit(ctx context.Context, workID string, patch ResumePatch, opts CommitOptions) (Point, error) {
	return s.commitInternal(ctx, workID, Point{}, patch, true, opts)
}

type muGuard struct {
	mu     *sync.Mutex
	locked bool
}

func lockMuGuard(mu *sync.Mutex) *muGuard {
	mu.Lock()
	return &muGuard{mu: mu, locked: true}
}

func (g *muGuard) lock() {
	if !g.locked {
		g.mu.Lock()
		g.locked = true
	}
}

func (g *muGuard) unlock() {
	if g.locked {
		g.mu.Unlock()
		g.locked = false
	}
}

func (s *Store) commitInternal(ctx context.Context, workID string, point Point, patch ResumePatch, isResume bool, opts CommitOptions) (Point, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	guard := lockMuGuard(&s.mu)
	defer guard.unlock()

	if err := s.checkReady(); err != nil {
		return Point{}, err
	}
	if err := ctx.Err(); err != nil {
		return Point{}, err
	}
	tx, err := s.readTransaction(workID)
	if err != nil {
		return Point{}, err
	}
	if _, ok := s.catalog.Points[workID]; ok {
		return Point{}, ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", workID)); !errors.Is(err, os.ErrNotExist) {
		return Point{}, s.uncertainError(err)
	}

	descPath := filepath.Join("descriptors", workID+".json")
	if isResume {
		if tx.Phase != "sealing" || tx.Point == nil {
			return Point{}, ErrConflict
		}
		if tx.Point.Check.Reason == SealingReasonSyncWritebackFailed {
			return Point{}, ErrConflict
		}
		if info, descErr := s.root.Lstat(descPath); descErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return Point{}, s.uncertainError(ErrUnsafe)
			}
			var existing Point
			if readErr := s.readJSON(descPath, &existing); readErr != nil {
				return Point{}, s.uncertainError(readErr)
			}
			if existing.ID != workID || existing.StoreID != s.identity.ID || existing.UDID != s.identity.UDID || existing.JobID != tx.JobID || existing.EpochID != tx.Point.EpochID {
				return Point{}, s.uncertainError(ErrInvalid)
			}
		} else if !errors.Is(descErr, os.ErrNotExist) {
			return Point{}, s.uncertainError(descErr)
		}
		merged := *tx.Point
		merged.Generation = patch.Generation
		merged.State = patch.State
		merged.Check = patch.Check
		point = s.prepareCommitPoint(workID, tx.JobID, merged)
	} else {
		if tx.ExplicitDelete || (tx.Phase != "work" && !(tx.Phase == "sealing" && tx.Point != nil && !tx.Point.BytesKnown && tx.Point.EpochID == point.EpochID && tx.Point.Check.Reason != SealingReasonSyncWritebackFailed)) {
			return Point{}, ErrConflict
		}
		if _, err = s.root.Lstat(descPath); !errors.Is(err, os.ErrNotExist) {
			return Point{}, s.uncertainError(err)
		}
		point = s.prepareCommitPoint(workID, tx.JobID, point)
	}
	if point.CommittedAt.Before(point.CompletedAt) {
		point.CommittedAt = point.CompletedAt
	}
	if err = point.Validate(s.identity); err != nil {
		return Point{}, err
	}

	writer, err := s.lockWork(workID, syscall.LOCK_EX)
	if err != nil {
		return Point{}, err
	}
	defer writer.Close()

	workPath := filepath.Join("work", workID)
	udidPath := filepath.Join(workPath, s.identity.UDID)
	if err = s.checkObjectShape(workPath); err != nil {
		return Point{}, err
	}
	baseMount, err := s.storeBaseMount()
	if err != nil {
		return Point{}, err
	}
	containerInfo, err := writer.Stat()
	if err != nil {
		return Point{}, err
	}
	writerMount, err := mountIdentity(writer)
	if err != nil {
		return Point{}, err
	}
	if writerMount != baseMount {
		return Point{}, ErrUnsafe
	}
	udidInfo, err := s.root.Lstat(udidPath)
	if err != nil {
		return Point{}, err
	}
	if !udidInfo.IsDir() {
		return Point{}, ErrUnsafe
	}
	containerRoot, err := s.root.OpenRoot(workPath)
	if err != nil {
		return Point{}, err
	}
	defer containerRoot.Close()

	udid := s.identity.UDID
	emitter := newSealProgressEmitter(opts.Progress)

	// 保存尝试前事务快照。仅当事务已处于 sealing（已完成传输）时，在 Pass 1 刷盘前持久写入 sync_started：
	// - 若中途硬重启（SIGKILL/OOM/掉电），重启后自动续跑但封顶按 pending 归档，既保住数据又绝不污染 normal 基线；
	// - 若本轮在无写回错误下干净退出（暂停/SIGTERM/校验变更），恢复为 origTx；
	// - 仅当实际捕获 ErrSyncWriteback（EIO/ENOSPC/EDQUOT）时，尽力落盘 sync_writeback_failed（方案 B）；
	// - 直接从 phase="work" 提交（如历史导入）不预写 sealing，保持扫描期中断后仍可干净回收重导。
	origTx := tx
	if tx.Point != nil {
		cp := *tx.Point
		origTx.Point = &cp
	}
	baseMarkerPoint := point
	if origTx.Point != nil {
		baseMarkerPoint = *origTx.Point
	}
	baseMarkerPoint.State = "pending"
	baseMarkerPoint.Bytes, baseMarkerPoint.BytesKnown = 0, false
	baseMarkerPoint.Check.State = "unavailable"
	if baseMarkerPoint.Check.Scope == "" {
		baseMarkerPoint.Check.Scope = "quick"
	}
	if baseMarkerPoint.Check.CheckedAt.IsZero() {
		baseMarkerPoint.Check.CheckedAt = baseMarkerPoint.CompletedAt
	}

	wroteSyncStart := false
	if origTx.Phase == "sealing" {
		syncStartPoint := baseMarkerPoint
		syncStartPoint.Check.Reason = SealingReasonSyncStarted
		syncStartTx := tx
		syncStartTx.Phase = "sealing"
		syncStartTx.Point = &syncStartPoint
		if err = s.stage("sync-start", func() error { return s.saveTransaction(syncStartTx) }); err != nil {
			return Point{}, s.uncertainError(err)
		}
		wroteSyncStart = true
	}

	abortPreIntent := func(cause error) error {
		if errors.Is(cause, ErrSyncWriteback) {
			// Linux 页缓存写回错误仅上报一次：实际捕获后尽力落盘 sync_writeback_failed，
			// 若落盘亦因磁盘满/I/O 失败，则标记库不确定并保留 ErrSyncWriteback 供上层内存兜底。
			guard.lock()
			suspectPoint := baseMarkerPoint
			suspectPoint.Check.Reason = SealingReasonSyncWritebackFailed
			suspectTx := tx
			suspectTx.Phase = "sealing"
			suspectTx.Point = &suspectPoint
			if writeErr := s.saveTransaction(suspectTx); writeErr != nil {
				return errors.Join(cause, s.uncertainError(writeErr))
			}
			return cause
		}
		if wroteSyncStart {
			guard.lock()
			if restoreErr := s.saveTransaction(origTx); restoreErr != nil {
				return errors.Join(cause, s.uncertainError(restoreErr))
			}
		}
		return cause
	}

	// 释放 Store.mu 执行长阶段 Pass 1（同步+预扫）与 Pass 2（元数据复核），
	// 全程保留 opMu 与 lockWork(EX) 串行化写入，同时让 Snapshot / Acquire / PlanGC 零阻塞。
	guard.unlock()

	var preSync treeStamp
	err = s.stage("data", func() error {
		var passErr error
		preSync, passErr = sealPass1(ctx, containerRoot, udid, baseMount, opts, emitter)
		return passErr
	})
	if err != nil {
		return Point{}, abortPreIntent(err)
	}

	var postSync treeStamp
	err = s.stage("verify", func() error {
		var passErr error
		postSync, passErr = sealPass2(ctx, containerRoot, udid, baseMount, emitter, preSync.Files)
		return passErr
	})
	if err != nil {
		return Point{}, abortPreIntent(err)
	}
	if postSync.Digest != preSync.Digest {
		return Point{}, abortPreIntent(ErrChanged)
	}

	// 先切入 publishing 通知上层关闭暂停受理，再做最终 ctx.Err() 检查，
	// 与 requestSealingPause 在同一同步边界内消除「返回 202 却继续发布」窗口。
	emitter.emit(true, CommitProgress{
		Phase:        "publishing",
		ScannedFiles: preSync.Files,
		SyncedFiles:  preSync.Files,
		Bytes:        preSync.Bytes,
	})
	if err := ctx.Err(); err != nil {
		return Point{}, abortPreIntent(err)
	}

	// 重新获取 Store.mu 进入不可逆元数据短尾（写 intent/descriptor/ready → rename → catalog）。
	guard.lock()
	if err := s.checkReady(); err != nil {
		return Point{}, err
	}
	if _, ok := s.catalog.Points[workID]; ok {
		return Point{}, abortPreIntent(ErrConflict)
	}
	if _, err = s.root.Lstat(filepath.Join("objects", workID)); !errors.Is(err, os.ErrNotExist) {
		return Point{}, s.uncertainError(err)
	}
	// 写 intent 前通过已打开目录 FD 复核活路径的 inode 与 mount ID，失败时可通过 abortPreIntent 干净回滚。
	if err = s.verifyLiveWorkSource(workID, containerInfo, udidInfo, writer, baseMount); err != nil {
		return Point{}, abortPreIntent(err)
	}

	committedAt := time.Now().UTC()
	if committedAt.Before(point.CompletedAt) {
		committedAt = point.CompletedAt
	}
	point.CommittedAt = committedAt
	point.Bytes, point.BytesKnown = preSync.Bytes, true
	// intent 阶段保留原始传输证据（transfer_confirmed / transfer_unconfirmed / sync_started），
	// 直到原子切换 ready 才写入最终点，避免在 descriptor 前中断丢失已确认传输基线。
	// 直接从 phase=work 提交（如历史导入）或旧版 BytesKnown=true 事务固定规范为 transfer_unconfirmed。
	intentPoint := point
	if origTx.Phase == "sealing" && origTx.Point != nil && !(origTx.Point.BytesKnown && origTx.Point.Check.Reason == "") {
		intentPoint = *origTx.Point
	} else {
		intentPoint.Bytes, intentPoint.BytesKnown = 0, false
		intentPoint.State = "pending"
		intentPoint.Check = Check{
			State:     "unavailable",
			Scope:     point.Check.Scope,
			CheckedAt: point.Check.CheckedAt,
			Reason:    SealingReasonTransferUnconfirmed,
		}
		if intentPoint.Check.Scope == "" {
			intentPoint.Check.Scope = "quick"
		}
	}
	intentTx := tx
	intentTx.Point = &intentPoint
	intentTx.Phase = "sealing"
	if err = s.stage("intent", func() error { return s.saveTransaction(intentTx) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	// 元数据短尾落盘开始后不再响应调用方取消：必须完成发布或留下可恢复事务。
	tailCtx := context.WithoutCancel(ctx)
	if err = s.stage("descriptor", func() error { return s.writeJSON(descPath, point) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	tx.Point = &point
	tx.SourceStamp = "v2:" + hex.EncodeToString(postSync.PersistentDigest[:])
	tx.Phase = "ready"
	if err = s.stage("ready", func() error { return s.saveTransaction(tx) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	if err = s.publish(tailCtx, tx, false); err != nil {
		return Point{}, s.uncertainError(err)
	}
	return point, nil
}

func (s *Store) verifyLiveWorkSource(workID string, containerInfo, udidInfo os.FileInfo, writer *os.File, baseMount string) error {
	workPath := filepath.Join("work", workID)
	udidPath := filepath.Join(workPath, s.identity.UDID)

	workParent, _, err := openVerifiedDir(s.root, "work", baseMount, nil)
	if err != nil {
		return err
	}
	_ = workParent.Close()

	liveWork, _, err := openVerifiedDir(s.root, workPath, baseMount, containerInfo)
	if err != nil {
		return err
	}
	_ = liveWork.Close()

	liveUdid, _, err := openVerifiedDir(s.root, udidPath, baseMount, udidInfo)
	if err != nil {
		return err
	}
	_ = liveUdid.Close()

	if err = s.checkObjectShape(workPath); err != nil {
		return err
	}
	curMount, err := mountIdentity(writer)
	if err != nil {
		return err
	}
	if curMount != baseMount {
		return ErrUnsafe
	}
	return nil
}
func (s *Store) checkObjectShape(path string) error {
	info, err := s.root.Lstat(path)
	if err != nil || !info.IsDir() {
		return ErrUncertain
	}
	object, err := s.root.OpenRoot(path)
	if err != nil {
		return err
	}
	defer object.Close()
	entries, err := object.Open(".")
	if err != nil {
		return err
	}
	names, err := entries.Readdirnames(2)
	entries.Close()
	if err != nil && len(names) == 0 {
		return ErrUncertain
	}
	if len(names) != 1 || names[0] != s.identity.UDID {
		return ErrUncertain
	}
	info, err = object.Lstat(s.identity.UDID)
	if err != nil || !info.IsDir() {
		return ErrUncertain
	}
	return nil
}
func (s *Store) syncObject(ctx context.Context, path string) error {
	if err := s.checkObjectShape(path); err != nil {
		return err
	}
	object, err := s.root.OpenRoot(path)
	if err != nil {
		return err
	}
	defer object.Close()
	return syncTree(ctx, object)
}
func (s *Store) verifyObjectStamp(ctx context.Context, path string) (treeStamp, error) {
	if err := s.checkObjectShape(path); err != nil {
		return treeStamp{}, err
	}
	baseMount, err := s.storeBaseMount()
	if err != nil {
		return treeStamp{}, err
	}
	containerRoot, err := s.root.OpenRoot(path)
	if err != nil {
		return treeStamp{}, err
	}
	defer containerRoot.Close()
	return sealPass2(ctx, containerRoot, s.identity.UDID, baseMount, nil, 0)
}

func (s *Store) publish(ctx context.Context, tx transaction, verifySource bool) error {
	point := *tx.Point
	work, object := filepath.Join("work", point.ID), filepath.Join("objects", point.ID)
	if verifySource {
		path := work
		if _, err := s.root.Lstat(path); errors.Is(err, os.ErrNotExist) {
			path = object
		} else if err != nil {
			return err
		}
		stamps, err := s.verifyObjectStamp(ctx, path)
		if err != nil {
			return err
		}
		stamp := hex.EncodeToString(stamps.Digest[:])
		if strings.HasPrefix(tx.SourceStamp, "v2:") {
			stamp = "v2:" + hex.EncodeToString(stamps.PersistentDigest[:])
		}
		if tx.SourceStamp == "" || stamp != tx.SourceStamp {
			return ErrChanged
		}
	}
	var descriptor Point
	if err := s.readJSON(filepath.Join("descriptors", point.ID+".json"), &descriptor); err != nil {
		return err
	}
	if descriptor != point {
		return ErrInvalid
	}
	_, destErr := s.root.Lstat(object)
	if errors.Is(destErr, os.ErrNotExist) {
		if err := s.stage("rename", func() error {
			return persistence.RenameWithinRoot(s.root, work, object)
		}); err != nil {
			return err
		}
	} else if destErr != nil {
		return destErr
	} else {
		if !verifySource {
			return ErrConflict
		}
		if _, err := s.root.Lstat(work); !errors.Is(err, os.ErrNotExist) {
			return ErrUncertain
		}
	}
	if err := s.stage("parents", func() error { return s.syncDirs("work", "objects") }); err != nil {
		return err
	}
	next := s.catalog
	next.Points = clonePoints(s.catalog.Points)
	next.Baselines = cloneBaselines(s.catalog.Baselines)
	if existing, ok := next.Points[point.ID]; ok {
		if existing != point {
			return ErrInvalid
		}
	} else {
		if next.Revision == math.MaxUint64 {
			return ErrCapacity
		}
		next.Revision++
		next.Points[point.ID] = point
		if point.State == "normal" {
			next.Baselines[point.Generation.ID] = point.ID
		}
	}
	if err := s.stage("catalog", func() error { return s.writeJSON("catalog.json", next) }); err != nil {
		return err
	}
	s.setCatalog(next)
	return s.stage("cleanup", func() error {
		if err := s.root.Remove(filepath.Join("transactions", tx.ID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return s.syncDirs("transactions")
	})
}
func clonePoints(source map[string]Point) map[string]Point {
	target := make(map[string]Point, len(source))
	for k, v := range source {
		target[k] = v
	}
	return target
}
func cloneBaselines(source map[string]string) map[string]string {
	target := make(map[string]string, len(source))
	for k, v := range source {
		target[k] = v
	}
	return target
}
func (s *Store) AbortWork(ctx context.Context, id string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	guard := lockMuGuard(&s.mu)
	defer guard.unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkReady(); err != nil {
		return err
	}
	tx, err := s.readTransaction(id)
	if errors.Is(err, os.ErrNotExist) {
		// 回收结束后登记簿保存可能失败；只接受所有入口均不存在的幂等重试。
		for _, path := range []string{filepath.Join("work", id), filepath.Join("objects", id), filepath.Join("descriptors", id+".json")} {
			if _, e := s.root.Lstat(path); !errors.Is(e, os.ErrNotExist) {
				return ErrUncertain
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if tx.Phase != "work" {
		return ErrConflict
	}
	if _, ok := s.catalog.Points[id]; ok {
		return ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", id)); !errors.Is(err, os.ErrNotExist) {
		return ErrUncertain
	}
	if _, err = s.root.Lstat(filepath.Join("descriptors", id+".json")); !errors.Is(err, os.ErrNotExist) {
		return ErrUncertain
	}
	baseMount, err := s.storeBaseMount()
	if err != nil {
		return err
	}
	writer, err := s.lockWork(id, syscall.LOCK_EX)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var expectedInfo os.FileInfo
	if writer != nil {
		defer writer.Close()
		info, statErr := writer.Stat()
		if statErr != nil {
			return statErr
		}
		expectedInfo = info
	}
	// 已确认工作副本归属后释放 mu 执行慢目录删除，避免大树回收阻塞只读路径。
	guard.unlock()
	rmErr := removeWorkDirSafe(context.WithoutCancel(ctx), s.root, "work", id, expectedInfo, baseMount)
	if rmErr == nil {
		rmErr = s.syncDirs("work")
	}
	guard.lock()
	if rmErr != nil {
		return s.uncertainError(rmErr)
	}
	if err = s.root.Remove(filepath.Join("transactions", id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.uncertainError(err)
	}
	if err = s.syncDirs("transactions"); err != nil {
		return s.uncertainError(err)
	}
	return nil
}

// DiscardSealingWork 仅由显式失败兜底路径调用，拒绝非 sealing（尤其是 ready/已发布）事务。
// 严格顺序：删 descriptor 并刷盘 → 事务降级回 phase="work" 并刷盘（此后崩溃永不会再被发布）→
// 释放 Store.mu 安全跨挂载检查删 work/<id> → 删 transactions/<id>.json。
func (s *Store) DiscardSealingWork(ctx context.Context, id string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	guard := lockMuGuard(&s.mu)
	defer guard.unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkReady(); err != nil {
		return err
	}
	tx, err := s.readTransaction(id)
	if errors.Is(err, os.ErrNotExist) {
		for _, path := range []string{filepath.Join("work", id), filepath.Join("objects", id), filepath.Join("descriptors", id+".json")} {
			if _, e := s.root.Lstat(path); !errors.Is(e, os.ErrNotExist) {
				return ErrUncertain
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if tx.Phase != "sealing" && !(tx.Phase == "work" && tx.ExplicitDelete) {
		return ErrConflict
	}
	if _, ok := s.catalog.Points[id]; ok {
		return ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", id)); !errors.Is(err, os.ErrNotExist) {
		return ErrUncertain
	}
	baseMount, err := s.storeBaseMount()
	if err != nil {
		return err
	}
	writer, err := s.lockWork(id, syscall.LOCK_EX)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var expectedInfo os.FileInfo
	if writer != nil {
		defer writer.Close()
		info, statErr := writer.Stat()
		if statErr != nil {
			return statErr
		}
		expectedInfo = info
	}

	// Step 1：先清理可能残留的 descriptor（必须在降级到 phase="work" 之前，防止 Recover 判未认领）。
	if err = s.stage("discard-descriptor", func() error {
		if rmErr := s.root.Remove(filepath.Join("descriptors", id+".json")); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
		return s.syncDirs("descriptors")
	}); err != nil {
		return s.uncertainError(err)
	}

	// Step 2：持久降级为 phase="work", Point=nil, ExplicitDelete=true（保持 schema 1 与 v1.6.0 兼容），
	// 既杜绝删一半崩溃后被续跑发布，也支持同进程删树失败后幂等重试 DiscardSealingWork。
	if tx.Phase == "sealing" {
		downgraded := transaction{
			Schema:         1,
			ID:             id,
			StoreID:        s.identity.ID,
			JobID:          tx.JobID,
			Phase:          "work",
			ExplicitDelete: true,
		}
		if err = s.stage("discard-intent", func() error { return s.saveTransaction(downgraded) }); err != nil {
			return s.uncertainError(err)
		}
	}

	// Step 3：释放 mu 安全删除 work/<id>（锚定父目录与锁定对象，不跨入 bind mount，不阻塞只读路径）。
	guard.unlock()
	rmErr := s.stage("discard-data", func() error {
		if err := removeWorkDirSafe(context.WithoutCancel(ctx), s.root, "work", id, expectedInfo, baseMount); err != nil {
			return err
		}
		return s.syncDirs("work")
	})
	guard.lock()
	if rmErr != nil {
		return s.uncertainError(rmErr)
	}

	// Step 4：删除事务文件并同步父目录。
	if err = s.stage("discard-cleanup", func() error {
		if rmErr := s.root.Remove(filepath.Join("transactions", id+".json")); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
		return s.syncDirs("transactions")
	}); err != nil {
		return s.uncertainError(err)
	}
	return nil
}
