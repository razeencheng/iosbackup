package backupstore

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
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
	if tx.Phase != "work" {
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

func (s *Store) Commit(ctx context.Context, workID string, point Point) (Point, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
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
	if tx.Phase != "work" && !(tx.Phase == "sealing" && tx.Point != nil && !tx.Point.BytesKnown && tx.Point.EpochID == point.EpochID) {
		return Point{}, ErrConflict
	}
	if _, ok := s.catalog.Points[workID]; ok {
		return Point{}, ErrConflict
	}
	if _, err = s.root.Lstat(filepath.Join("objects", workID)); !errors.Is(err, os.ErrNotExist) {
		return Point{}, s.uncertainError(err)
	}
	if _, err = s.root.Lstat(filepath.Join("descriptors", workID+".json")); !errors.Is(err, os.ErrNotExist) {
		return Point{}, s.uncertainError(err)
	}
	writer, err := s.lockWork(workID, syscall.LOCK_EX)
	if err != nil {
		return Point{}, err
	}
	defer writer.Close()
	point = s.prepareCommitPoint(workID, tx.JobID, point)
	if err = point.Validate(s.identity); err != nil {
		return Point{}, err
	}
	if err = s.checkObjectShape(filepath.Join("work", workID)); err != nil {
		return Point{}, err
	}
	root, statErr := s.root.OpenRoot(filepath.Join("work", workID, s.identity.UDID))
	if statErr != nil {
		return Point{}, statErr
	}
	stats, statErr := stampTree(ctx, root)
	root.Close()
	if statErr != nil {
		return Point{}, statErr
	}
	point.Bytes, point.BytesKnown = stats.Bytes, true
	tx.Point = &point
	tx.Phase = "sealing"
	if err = s.stage("intent", func() error { return s.saveTransaction(tx) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	// 封存意图落盘后，调用方取消不再中断提交；服务必须完成或留下可恢复事务。
	ctx = context.WithoutCancel(ctx)
	if err = s.stage("data", func() error { return s.syncObject(ctx, filepath.Join("work", workID)) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	if err = s.stage("descriptor", func() error { return s.writeJSON(filepath.Join("descriptors", point.ID+".json"), point) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	stamp, stampErr := s.objectStamps(ctx, filepath.Join("work", workID))
	if stampErr != nil {
		return Point{}, s.uncertainError(stampErr)
	}
	if stamp.Digest != stats.Digest {
		return Point{}, s.uncertainError(ErrChanged)
	}
	tx.SourceStamp = "v2:" + hex.EncodeToString(stamp.PersistentDigest[:])
	tx.Phase = "ready"
	if err = s.stage("ready", func() error { return s.saveTransaction(tx) }); err != nil {
		return Point{}, s.uncertainError(err)
	}
	// ready 后不响应普通取消：必须完成或保留可恢复的提交，不先清理数据。
	if err = s.publish(tx); err != nil {
		return Point{}, s.uncertainError(err)
	}
	return point, nil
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
func (s *Store) publish(tx transaction) error {
	point := *tx.Point
	path := filepath.Join("work", point.ID)
	if _, err := s.root.Lstat(path); errors.Is(err, os.ErrNotExist) {
		path = filepath.Join("objects", point.ID)
	} else if err != nil {
		return err
	}
	stamps, err := s.objectStamps(context.Background(), path)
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
	var descriptor Point
	if err := s.readJSON(filepath.Join("descriptors", point.ID+".json"), &descriptor); err != nil {
		return err
	}
	if descriptor != point {
		return ErrInvalid
	}
	work, object := filepath.Join("work", point.ID), filepath.Join("objects", point.ID)
	_, destErr := s.root.Lstat(object)
	if errors.Is(destErr, os.ErrNotExist) {
		if err := s.stage("rename", func() error { return persistence.RenameWithinRoot(s.root, work, object) }); err != nil {
			return err
		}
	} else if destErr != nil {
		return destErr
	} else {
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
	s.mu.Lock()
	defer s.mu.Unlock()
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
	writer, err := s.lockWork(id, syscall.LOCK_EX)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if writer != nil {
		defer writer.Close()
	}
	// 已确认工作副本归属后完成清理，原 work 事务保护中途崩溃；sealing 事务禁止经此路径删除。
	if err = removeTree(context.WithoutCancel(ctx), s.root, filepath.Join("work", id)); err != nil {
		return s.uncertainError(err)
	}
	if err = s.syncDirs("work"); err != nil {
		return s.uncertainError(err)
	}
	if err = s.root.Remove(filepath.Join("transactions", id+".json")); err != nil {
		return s.uncertainError(err)
	}
	return s.syncDirs("transactions")
}

func (s *Store) objectStamp(ctx context.Context, path string) (string, error) {
	stamp, err := s.objectStamps(ctx, path)
	return hex.EncodeToString(stamp.Digest[:]), err
}

func (s *Store) objectStamps(ctx context.Context, path string) (treeStamp, error) {
	directory := filepath.Join(path, s.identity.UDID)
	info, err := s.root.Lstat(directory)
	if err != nil {
		return treeStamp{}, err
	}
	if !info.IsDir() {
		return treeStamp{}, ErrUnsafe
	}
	root, err := s.root.OpenRoot(directory)
	if err != nil {
		return treeStamp{}, err
	}
	defer root.Close()
	return stampTree(ctx, root)
}
