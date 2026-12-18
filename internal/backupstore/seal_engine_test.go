package backupstore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func (s *Store) objectStamp(ctx context.Context, path string) (string, error) {
	root, err := s.root.OpenRoot(filepath.Join(path, s.identity.UDID))
	if err != nil {
		return "", err
	}
	defer root.Close()
	stamp, err := stampTree(ctx, root)
	return hex.EncodeToString(stamp.Digest[:]), err
}

func resetSealTestHooks(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		fileSyncHook = nil
		mountIdentityFileHook = nil
	})
}

func TestSealPassDigestCompatibleWithLegacyAndHandlesExcludedEntries(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)

	// 制造多层普通文件以及位于 UDID 根下的 _unback_ 与 .iosbackup-unback-tmp 排除目录。
	for i := 0; i < 12; i++ {
		sub := filepath.Join(w.Directory, fmt.Sprintf("%02x", i%4))
		if err := os.MkdirAll(sub, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f-%d", i)), []byte(fmt.Sprintf("payload-%d", i)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(w.Directory, "Manifest.plist"), []byte("manifest-bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(w.Directory, "_unback_", "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Directory, "_unback_", "nested", "derived.bin"), []byte("excluded-payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(w.Directory, ".iosbackup-unback-old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Directory, ".iosbackup-unback-old", "temp"), []byte("tmp"), 0600); err != nil {
		t.Fatal(err)
	}

	legacyRoot, err := s.root.OpenRoot(filepath.Join("work", w.ID, s.identity.UDID))
	if err != nil {
		t.Fatalf("open legacy root: %v", err)
	}
	legacy, err := stampTree(context.Background(), legacyRoot)
	_ = legacyRoot.Close()
	if err != nil {
		t.Fatalf("legacy stampTree: %v", err)
	}

	var syncedMu sync.Mutex
	syncedPaths := map[string]int{}
	fileSyncHook = func(f *os.File, relPath string) error {
		syncedMu.Lock()
		syncedPaths[relPath]++
		syncedMu.Unlock()
		return f.Sync()
	}

	baseMount, err := s.storeBaseMount()
	if err != nil {
		t.Fatal(err)
	}
	containerRoot, err := s.root.OpenRoot(filepath.Join("work", w.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer containerRoot.Close()

	pass1, err := sealPass1(context.Background(), containerRoot, s.identity.UDID, baseMount, CommitOptions{SyncConcurrency: 2}, nil)
	if err != nil {
		t.Fatalf("sealPass1: %v", err)
	}
	pass2, err := sealPass2(context.Background(), containerRoot, s.identity.UDID, baseMount, nil, pass1.Files)
	if err != nil {
		t.Fatalf("sealPass2: %v", err)
	}

	if pass1 != legacy {
		t.Fatalf("pass1 stamp != legacy:\npass1=%+v\nlegacy=%+v", pass1, legacy)
	}
	if pass2 != legacy {
		t.Fatalf("pass2 stamp != legacy:\npass2=%+v\nlegacy=%+v", pass2, legacy)
	}

	// 容器目录、UDID 目录以及 _unback_ 排除条目都必须被 fsync，但不计入摘要与 Bytes。
	if syncedPaths["."] < 2 {
		t.Fatalf("expected both UDID '.' and container '.' synced, got count=%d", syncedPaths["."])
	}
	if syncedPaths[filepath.Join("_unback_", "nested", "derived.bin")] != 1 {
		t.Fatalf("expected _unback_ file synced once, got %v", syncedPaths)
	}

	// 排除目录下存在符号链接时，Pass 1 必须拒绝（保持旧 syncTree 安全边界）。
	if err := os.Symlink("/etc/passwd", filepath.Join(w.Directory, "_unback_", "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{SyncConcurrency: 2}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("expected ErrUnsafe for symlink under _unback_, got %v", err)
	}
}

func TestCommitReleasesMuForConcurrentReadsAndWaitsWorkersOnCancel(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)

	// 先提交一个已有历史点，用于验证封存长阶段期间只读路径零阻塞。
	oldWork, oldPoint := preparePoint(t, s)
	existing, err := s.Commit(context.Background(), oldWork.ID, oldPoint)
	if err != nil {
		t.Fatal(err)
	}

	w, p := preparePoint(t, s)
	p.Generation = oldPoint.Generation
	for i := 0; i < 6; i++ {
		if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf("blob-%d.bin", i)), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	staged := p
	staged.State = "pending"
	staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
	if err := s.StageSealing(w.ID, staged); err != nil {
		t.Fatal(err)
	}

	enteredSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var blockedOnce sync.Once
	var activeWorkers atomic.Int32
	var workerEnteredAfterCancel atomic.Bool
	var cancelled atomic.Bool

	fileSyncHook = func(f *os.File, relPath string) error {
		activeWorkers.Add(1)
		defer activeWorkers.Add(-1)
		if cancelled.Load() {
			workerEnteredAfterCancel.Store(true)
		}
		if strings.HasPrefix(relPath, "blob-") {
			blockedOnce.Do(func() {
				close(enteredSync)
				<-releaseSync
			})
		}
		return f.Sync()
	}

	ctx, cancel := context.WithCancel(context.Background())
	var progressMu sync.Mutex
	var progressEvents []CommitProgress
	commitDone := make(chan error, 1)
	go func() {
		_, cErr := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{
			SyncConcurrency: 2,
			Progress: func(cp CommitProgress) {
				progressMu.Lock()
				progressEvents = append(progressEvents, cp)
				progressMu.Unlock()
			},
		})
		commitDone <- cErr
	}()

	<-enteredSync

	// 1. Pass 1 阻塞期间，所有只读操作必须立即返回，不能卡死在 Store.mu。
	readDone := make(chan error, 1)
	go func() {
		if _, err := s.Snapshot(); err != nil {
			readDone <- fmt.Errorf("Snapshot: %w", err)
			return
		}
		if _, err := s.ReadSnapshot(); err != nil {
			readDone <- fmt.Errorf("ReadSnapshot: %w", err)
			return
		}
		if _, err := s.PlanGC(RetentionRequest{Policy: Policy{Enabled: true, Count: 2}, EpochID: p.EpochID, GenerationID: p.Generation.ID, Now: time.Now()}); err != nil {
			readDone <- fmt.Errorf("PlanGC: %w", err)
			return
		}
		lease, err := s.Acquire(existing.ID)
		if err != nil {
			readDone <- fmt.Errorf("Acquire: %w", err)
			return
		}
		if used, err := s.InUse(existing.ID); err != nil || !used {
			_ = lease.Close()
			readDone <- fmt.Errorf("InUse: used=%v err=%v", used, err)
			return
		}
		if err := lease.Close(); err != nil {
			readDone <- fmt.Errorf("lease.Close: %w", err)
			return
		}
		// TryScanWork 必须非阻塞立即返回 ErrBusy。
		if _, err := s.TryScanWork(); !errors.Is(err, ErrBusy) {
			readDone <- fmt.Errorf("TryScanWork = %v, want ErrBusy", err)
			return
		}
		readDone <- nil
	}()

	select {
	case rErr := <-readDone:
		if rErr != nil {
			close(releaseSync)
			t.Fatalf("concurrent read failed while Pass 1 running: %v", rErr)
		}
	case <-time.After(3 * time.Second):
		close(releaseSync)
		t.Fatal("concurrent reads blocked on Store.mu during Pass 1")
	}

	// 2. 取消封存：CommitWithOptions 必须等待在途 worker 退出（不能提前释放 opMu）。
	cancelled.Store(true)
	cancel()
	select {
	case err := <-commitDone:
		close(releaseSync)
		t.Fatalf("CommitWithOptions returned early while fsync worker still running: %v", err)
	case <-time.After(120 * time.Millisecond):
	}

	close(releaseSync)
	select {
	case err := <-commitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CommitWithOptions did not exit after releasing blocked fsync")
	}
	if activeWorkers.Load() != 0 {
		t.Fatalf("in-flight workers leaked: %d", activeWorkers.Load())
	}

	// 3. 取消不污染 Store.uncertain，不写 descriptor，磁盘保持 phase=sealing, BytesKnown=false。
	if _, err := s.ReadSnapshot(); err != nil {
		t.Fatalf("store poisoned after Pass 1 cancel: %v", err)
	}
	sealing, err := s.SealingWork()
	if err != nil || len(sealing) != 1 || sealing[0].ID != w.ID || sealing[0].BytesKnown {
		t.Fatalf("unexpected sealing after cancel: %+v (%v)", sealing, err)
	}
	if _, err := os.Stat(filepath.Join(s.path, "descriptors", w.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("descriptor written before cancel boundary: %v", err)
	}

	// 4. 取消之后可以无缝 ResumeCommit 发布成功。
	fileSyncHook = nil
	resumed, err := s.ResumeCommit(context.Background(), w.ID, ResumePatch{
		Generation: p.Generation,
		State:      "normal",
		Check:      p.Check,
	}, CommitOptions{SyncConcurrency: 2})
	if err != nil {
		t.Fatalf("ResumeCommit after cancel: %v", err)
	}
	if !resumed.BytesKnown || resumed.Bytes <= 0 || resumed.State != "normal" {
		t.Fatalf("unexpected resumed point: %+v", resumed)
	}
	progressMu.Lock()
	if len(progressEvents) == 0 {
		t.Fatal("expected CommitProgress events")
	}
	progressMu.Unlock()
}

func TestCommitCancelAtPass2VsPostDescriptor(t *testing.T) {
	t.Run("cancel during verify leaves sealing intact and store ready", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		staged := p
		staged.State = "pending"
		staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, staged); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.step = func(stage string) error {
			if stage == "verify.before" {
				cancel()
			}
			return nil
		}
		if _, err := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		s.step = nil
		if _, err := s.ReadSnapshot(); err != nil {
			t.Fatalf("store poisoned after Pass 2 cancel: %v", err)
		}
		if sealing, err := s.SealingWork(); err != nil || len(sealing) != 1 || sealing[0].BytesKnown {
			t.Fatalf("unexpected sealing after Pass 2 cancel: %+v %v", sealing, err)
		}
	})

	t.Run("cancel after descriptor finishes publishing", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		ctx, cancel := context.WithCancel(context.Background())
		s.step = func(stage string) error {
			if stage == "descriptor.after" {
				cancel()
			}
			return nil
		}
		got, err := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{})
		if err != nil {
			t.Fatalf("cancel after descriptor must still publish: %v", err)
		}
		c, err := s.ReadSnapshot()
		if err != nil || c.Points[got.ID].ID == "" {
			t.Fatalf("point not published after descriptor.after cancel: %+v %v", c, err)
		}
	})

	t.Run("unstaged migration Commit cancelled in Pass 1 keeps phase=work", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		ctx, cancel := context.WithCancel(context.Background())
		s.step = func(stage string) error {
			if stage == "data.before" {
				cancel()
			}
			return nil
		}
		if _, err := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		s.step = nil
		if sealing, err := s.SealingWork(); err != nil || len(sealing) != 0 {
			t.Fatalf("migration cancel should not leave sealing: %+v %v", sealing, err)
		}
		if ids, err := s.UncommittedWork(); err != nil || len(ids) != 1 || ids[0] != w.ID {
			t.Fatalf("migration cancel should keep work: %v %v", ids, err)
		}
		if err := s.AbortWork(context.Background(), w.ID); err != nil {
			t.Fatalf("AbortWork after migration cancel: %v", err)
		}
	})
}

func TestCommitRejectsTailPathSwapBeforeRename(t *testing.T) {
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	replacement := filepath.Join(t.TempDir(), "fake-work")
	if err := os.MkdirAll(filepath.Join(replacement, "PHONE"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "PHONE", "Info.plist"), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	backupOrig := filepath.Join(t.TempDir(), "orig-work")
	s.step = func(stage string) error {
		if stage == "verify.after" {
			if err := os.Rename(w.Parent, backupOrig); err != nil {
				return err
			}
			return os.Rename(replacement, w.Parent)
		}
		return nil
	}
	if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); !errors.Is(err, ErrChanged) {
		t.Fatalf("path swap before rename must return ErrChanged, got %v", err)
	}
	c, err := s.ReadSnapshot()
	if err != nil || len(c.Points) != 0 {
		t.Fatalf("swapped work became visible: %+v %v", c, err)
	}
}

func TestCommitWritebackSyncErrorPersistsSuspectAndBlocksResume(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EIO, syscall.ENOSPC} {
		t.Run(errno.Error(), func(t *testing.T) {
			resetSealTestHooks(t)
			s := storeFixture(t)
			w, p := preparePoint(t, s)
			if err := os.WriteFile(filepath.Join(w.Directory, "payload.bin"), []byte("important"), 0600); err != nil {
				t.Fatal(err)
			}
			staged := p
			staged.State = "pending"
			staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
			if err := s.StageSealing(w.ID, staged); err != nil {
				t.Fatal(err)
			}

			fileSyncHook = func(f *os.File, relPath string) error {
				if relPath == "payload.bin" {
					return errno
				}
				return f.Sync()
			}
			_, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{SyncConcurrency: 2})
			if !errors.Is(err, ErrSyncWriteback) || !errors.Is(err, errno) {
				t.Fatalf("expected ErrSyncWriteback wrapping %v, got %v", errno, err)
			}
			fileSyncHook = nil

			// 重启后仍必须保留 sync_writeback_failed 标记，并拒绝 ResumeCommit 发布。
			path, id := s.path, s.identity.ID
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restart, err := Open(path, "PHONE", id)
			if err != nil {
				t.Fatal(err)
			}
			defer restart.Close()
			if _, err := restart.Recover(context.Background()); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			sealing, err := restart.SealingWork()
			if err != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonSyncWritebackFailed {
				t.Fatalf("expected persisted sync_writeback_failed reason, got %+v %v", sealing, err)
			}
			if _, err := restart.ResumeCommit(context.Background(), w.ID, ResumePatch{
				Generation: p.Generation,
				State:      "normal",
				Check:      p.Check,
			}, CommitOptions{}); !errors.Is(err, ErrConflict) {
				t.Fatalf("ResumeCommit on suspect work must fail with ErrConflict, got %v", err)
			}
			if err := restart.DiscardSealingWork(context.Background(), w.ID); err != nil {
				t.Fatalf("DiscardSealingWork on suspect work: %v", err)
			}
			if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 0 {
				t.Fatalf("sealing still present after discard: %+v %v", sealing, err)
			}
		})
	}
}

func TestResumeCommitFromInterruptedDescriptorAndPreservesImmutableFields(t *testing.T) {
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	p.CompletedAt = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	p.Day = "2026-05-01"
	p.Timezone = "UTC"
	p.Manual = true

	// 模拟在 descriptor.after（ready 之前）崩溃留下 BytesKnown=true 与旧 descriptor。
	s.step = func(stage string) error {
		if stage == "descriptor.after" {
			return errors.New("crash after descriptor")
		}
		return nil
	}
	if _, err := s.Commit(context.Background(), w.ID, p); err == nil {
		t.Fatal("expected injected descriptor.after error")
	}
	s.step = nil
	if _, err := s.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	newCheck := Check{State: "passed", Scope: "quick", CheckedAt: time.Now().UTC(), MetadataComplete: true}
	resumed, err := s.ResumeCommit(context.Background(), w.ID, ResumePatch{
		Generation: p.Generation,
		State:      "normal",
		Check:      newCheck,
	}, CommitOptions{SyncConcurrency: 2})
	if err != nil {
		t.Fatalf("ResumeCommit from descriptor.after: %v", err)
	}
	if !resumed.CompletedAt.Equal(p.CompletedAt) || !resumed.Manual || resumed.EpochID != p.EpochID || resumed.JobID != "test-job" {
		t.Fatalf("immutable fields not inherited: got %+v want %+v", resumed, p)
	}
	if !resumed.Check.MetadataComplete {
		t.Fatalf("patch check not applied: %+v", resumed.Check)
	}
}

func TestDiscardSealingWorkCrashSafetyAndRejectsReadyOrPublished(t *testing.T) {
	// 1. 拒绝 phase=work、phase=ready 与已发布点。
	t.Run("rejects non-sealing phases", func(t *testing.T) {
		s := storeFixture(t)
		w1, p1 := preparePoint(t, s)
		if err := s.DiscardSealingWork(context.Background(), w1.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("DiscardSealingWork on work = %v, want ErrConflict", err)
		}
		published, err := s.Commit(context.Background(), w1.ID, p1)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DiscardSealingWork(context.Background(), published.ID); !errors.Is(err, ErrUncertain) && !errors.Is(err, ErrConflict) {
			t.Fatalf("DiscardSealingWork on published = %v, want ErrConflict/ErrUncertain", err)
		}

		// ready 阶段事务必须拒绝 DiscardSealingWork。
		w2, p2 := preparePoint(t, s)
		s.step = func(stage string) error {
			if stage == "ready.after" {
				return errors.New("stop at ready")
			}
			return nil
		}
		if _, err := s.Commit(context.Background(), w2.ID, p2); err == nil {
			t.Fatal("expected ready.after fault")
		}
		s.step = nil
		// 直接清 uncertain 验证 phase check 本身拒绝 ready。
		s.mu.Lock()
		s.uncertain = false
		s.mu.Unlock()
		if err := s.DiscardSealingWork(context.Background(), w2.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("DiscardSealingWork on ready = %v, want ErrConflict", err)
		}
	})

	// 2. 在清理每一步崩溃后重启：一旦进入 discard-intent.after，半删残树绝不能被 ResumeCommit 发布！
	for _, stage := range []string{"discard-descriptor.after", "discard-intent.after", "discard-data.before", "discard-data.after", "discard-cleanup.before"} {
		t.Run("fault_"+stage, func(t *testing.T) {
			s := storeFixture(t)
			w, p := preparePoint(t, s)
			if err := os.WriteFile(filepath.Join(w.Directory, "extra.bin"), []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			staged := p
			staged.State = "pending"
			staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
			if err := s.StageSealing(w.ID, staged); err != nil {
				t.Fatal(err)
			}
			// 写一个模拟残留 descriptor 验证 Step 1 会先清理它。
			descPoint := s.prepareCommitPoint(w.ID, "test-job", staged)
			if err := s.writeJSON(filepath.Join("descriptors", w.ID+".json"), descPoint); err != nil {
				t.Fatal(err)
			}

			s.step = func(name string) error {
				if name == stage {
					if stage == "discard-data.before" {
						// 模拟半删残树：删除一个文件后崩溃。
						_ = os.Remove(filepath.Join(w.Directory, "extra.bin"))
					}
					return errors.New("crash at " + stage)
				}
				return nil
			}
			if err := s.DiscardSealingWork(context.Background(), w.ID); err == nil {
				t.Fatalf("fault %s not reached", stage)
			}
			s.step = nil

			path, id := s.path, s.identity.ID
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restart, err := Open(path, "PHONE", id)
			if err != nil {
				t.Fatal(err)
			}
			defer restart.Close()
			if _, err := restart.Recover(context.Background()); err != nil {
				t.Fatalf("Recover after %s: %v", stage, err)
			}
			if stage == "discard-descriptor.after" {
				// 尚未降级前：仍是 sealing，可重新 DiscardSealingWork 完成清理。
				if err := restart.DiscardSealingWork(context.Background(), w.ID); err != nil {
					t.Fatalf("retry DiscardSealingWork after %s: %v", stage, err)
				}
			} else {
				// 降级后：绝不再出现在 SealingWork，ResumeCommit 必须返回 ErrConflict，且 AbortWork 可彻底清理残树。
				if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 0 {
					t.Fatalf("discarded work still in SealingWork after %s: %+v %v", stage, sealing, err)
				}
				if _, err := restart.ResumeCommit(context.Background(), w.ID, ResumePatch{
					Generation: p.Generation,
					State:      "normal",
					Check:      p.Check,
				}, CommitOptions{}); !errors.Is(err, ErrConflict) {
					t.Fatalf("ResumeCommit on partially discarded tree must fail with ErrConflict after %s, got %v", stage, err)
				}
				if err := restart.AbortWork(context.Background(), w.ID); err != nil {
					t.Fatalf("AbortWork cleanup after %s: %v", stage, err)
				}
			}
			if _, err := os.Stat(w.Parent); !os.IsNotExist(err) {
				t.Fatalf("work dir still exists after final cleanup (%s): %v", stage, err)
			}
		})
	}
}

func TestMountBoundaryRejectsBindMountsInPass1Pass2AndSafeRemove(t *testing.T) {
	t.Run("directory bind mount rejected by Pass 1 and never entered by DiscardSealingWork", func(t *testing.T) {
		resetSealTestHooks(t)
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		mountedDir := filepath.Join(w.Directory, "mounted")
		if err := os.Mkdir(mountedDir, 0700); err != nil {
			t.Fatal(err)
		}
		precious := filepath.Join(mountedDir, "host-secret.txt")
		if err := os.WriteFile(precious, []byte("do-not-delete"), 0600); err != nil {
			t.Fatal(err)
		}
		staged := p
		staged.State = "pending"
		staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, staged); err != nil {
			t.Fatal(err)
		}

		mountedInfo, err := os.Lstat(mountedDir)
		if err != nil {
			t.Fatal(err)
		}
		mountIdentityFileHook = func(f *os.File) (string, error) {
			info, err := f.Stat()
			if err != nil {
				return "", err
			}
			if os.SameFile(info, mountedInfo) {
				return "999999", nil
			}
			return "100", nil
		}

		if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("Pass 1 must reject directory bind mount with ErrUnsafe, got %v", err)
		}
		if err := s.DiscardSealingWork(context.Background(), w.ID); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("DiscardSealingWork must refuse descending into bind mount, got %v", err)
		}
		if data, err := os.ReadFile(precious); err != nil || string(data) != "do-not-delete" {
			t.Fatalf("file inside bind mount was modified or deleted: %v %q", err, string(data))
		}
	})
}

func TestSealPass1WritebackErrorOverridesEarlierOrdinaryError(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf("f-%d.dat", i)), []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	staged := p
	staged.State = "pending"
	staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
	if err := s.StageSealing(w.ID, staged); err != nil {
		t.Fatal(err)
	}

	// 让 worker 1 先触发普通错误（ErrChanged），同时 worker 2 处于在途 fsync 并随后返回 EIO；
	// ErrSyncWriteback 必须覆盖先到的普通错误并保留可疑标记。
	var entered atomic.Int32
	bothEntered := make(chan struct{})
	firstFailed := make(chan struct{})
	fileSyncHook = func(_ *os.File, relPath string) error {
		if relPath == "Info.plist" {
			return nil
		}
		n := entered.Add(1)
		if n == 2 {
			close(bothEntered)
		}
		if n == 1 {
			<-bothEntered
			close(firstFailed)
			return ErrChanged
		}
		if n == 2 {
			<-firstFailed
			time.Sleep(20 * time.Millisecond)
			return syscall.EIO
		}
		return nil
	}

	_, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{SyncConcurrency: 2})
	if !errors.Is(err, ErrSyncWriteback) {
		t.Fatalf("expected ErrSyncWriteback to beat earlier ErrChanged, got %v", err)
	}
	sealing, sErr := s.SealingWork()
	if sErr != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonSyncWritebackFailed {
		t.Fatalf("expected persisted sync_writeback_failed marker, got %+v, %v", sealing, sErr)
	}
}

func TestPrePass1SyncMarkerProtectsUnstagedWritebackAndCleanPauseRestores(t *testing.T) {
	t.Run("direct Commit from phase=work persists suspect marker on ENOSPC and blocks retry", func(t *testing.T) {
		resetSealTestHooks(t)
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		if err := os.WriteFile(filepath.Join(w.Directory, "payload.bin"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		fileSyncHook = func(_ *os.File, relPath string) error {
			if strings.HasSuffix(relPath, "payload.bin") {
				return syscall.ENOSPC
			}
			return nil
		}
		if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); !errors.Is(err, ErrSyncWriteback) {
			t.Fatalf("expected ErrSyncWriteback, got %v", err)
		}
		fileSyncHook = nil
		sealing, err := s.SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonSyncWritebackFailed {
			t.Fatalf("direct Commit ENOSPC must leave sync_writeback_failed marker, got %+v, %v", sealing, err)
		}
		if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); !errors.Is(err, ErrConflict) {
			t.Fatalf("retrying Commit after ENOSPC must return ErrConflict, got %v", err)
		}
	})

	t.Run("hard crash after sync-start leaves sync_started and remains resumable as pending", func(t *testing.T) {
		resetSealTestHooks(t)
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		staged := p
		staged.State = "pending"
		staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, staged); err != nil {
			t.Fatal(err)
		}
		// 模拟刚写完 sync-start 标记就硬崩溃（SIGKILL/OOM/掉电，未执行干净退出还原）：
		// 直接复制磁盘事务快照再重开，验证重启后保留 sync_started 且可安全续跑归档。
		snapDir := t.TempDir()
		s.step = func(stage string) error {
			if stage == "sync-start.after" {
				data, err := os.ReadFile(filepath.Join(s.path, "transactions", w.ID+".json"))
				if err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(snapDir, "tx.json"), data, 0600); err != nil {
					return err
				}
				return errors.New("stop-after-snapshot")
			}
			return nil
		}
		if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); err == nil {
			t.Fatal("expected injected error")
		}
		s.step = nil
		raw, err := os.ReadFile(filepath.Join(snapDir, "tx.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.path, "transactions", w.ID+".json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		path, id := s.path, s.identity.ID
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		restart, err := Open(path, "PHONE", id)
		if err != nil {
			t.Fatal(err)
		}
		defer restart.Close()
		if _, err := restart.Recover(context.Background()); err != nil {
			t.Fatalf("Recover after hard crash: %v", err)
		}
		sealing, err := restart.SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonSyncStarted {
			t.Fatalf("hard crash mid-Pass-1 must surface sync_started, got %+v, %v", sealing, err)
		}
		published, err := restart.ResumeCommit(context.Background(), w.ID, ResumePatch{
			Generation: p.Generation,
			State:      "pending",
			Check:      Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferUnconfirmed, CheckedAt: p.CompletedAt},
		}, CommitOptions{})
		if err != nil {
			t.Fatalf("ResumeCommit after hard crash mid-Pass-1 must succeed as pending, got %v", err)
		}
		if published.State != "pending" {
			t.Fatalf("published.State = %q, want pending", published.State)
		}
	})

	t.Run("direct Commit from phase=work does not pre-write sealing on Pass 1 cancel", func(t *testing.T) {
		resetSealTestHooks(t)
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		if err := os.WriteFile(filepath.Join(w.Directory, "import.bin"), []byte("src"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		fileSyncHook = func(_ *os.File, _ string) error {
			cancel()
			return nil
		}
		if _, err := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		fileSyncHook = nil
		scan, err := s.ScanWork()
		if err != nil {
			t.Fatal(err)
		}
		if len(scan.Sealing) != 0 || len(scan.Uncommitted) != 1 || scan.Uncommitted[0] != w.ID {
			t.Fatalf("direct Commit cancel must leave phase=work cleanly reclaimable, got %+v", scan)
		}
	})

	t.Run("clean pause drains in-flight I/O and restores transfer_confirmed", func(t *testing.T) {
		resetSealTestHooks(t)
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		for i := 0; i < 6; i++ {
			if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf("p-%d.dat", i)), []byte("ok"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		staged := p
		staged.State = "pending"
		staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, staged); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var count atomic.Int32
		fileSyncHook = func(_ *os.File, _ string) error {
			if count.Add(1) == 2 {
				cancel()
			}
			return nil
		}
		if _, err := s.CommitWithOptions(ctx, w.ID, p, CommitOptions{SyncConcurrency: 2}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		fileSyncHook = nil
		sealing, err := s.SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonTransferConfirmed {
			t.Fatalf("clean pause must restore transfer_confirmed, got %+v, %v", sealing, err)
		}
	})
}

func TestDiscardSealingWorkIdempotentRetryAfterDowngrade(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	staged := p
	staged.State = "pending"
	staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonSyncWritebackFailed, CheckedAt: p.CompletedAt}
	if err := s.StageSealing(w.ID, staged); err != nil {
		t.Fatal(err)
	}
	// 普通 phase=work（无 ExplicitDelete）仍必须被 DiscardSealingWork 拒绝。
	normalWork, err := s.NewWork("normal-writable")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DiscardSealingWork(context.Background(), normalWork.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("normal phase=work must be rejected by DiscardSealingWork, got %v", err)
	}

	s.step = func(stage string) error {
		if stage == "discard-data.before" {
			return errors.New("transient disk busy")
		}
		return nil
	}
	if err := s.DiscardSealingWork(context.Background(), w.ID); err == nil {
		t.Fatal("expected discard-data failure")
	}
	s.step = nil
	if _, err := s.Recover(context.Background()); err != nil {
		t.Fatalf("Recover after discard-data failure: %v", err)
	}
	// 已降级为 phase=work + ExplicitDelete=true：同进程再次调用 DiscardSealingWork 必须幂等成功，而 Commit/StageSealing 拒绝。
	if _, err := s.Commit(context.Background(), w.ID, p); !errors.Is(err, ErrConflict) {
		t.Fatalf("Commit on downgraded discard tx must return ErrConflict, got %v", err)
	}
	if err := s.DiscardSealingWork(context.Background(), w.ID); err != nil {
		t.Fatalf("idempotent retry of DiscardSealingWork failed: %v", err)
	}
	if _, err := os.Stat(w.Parent); !os.IsNotExist(err) {
		t.Fatalf("work dir still exists after retry: %v", err)
	}
}

func TestCommitPreservesTransferConfirmedAcrossIntentAndDescriptorFaults(t *testing.T) {
	for _, stage := range []string{"intent.after", "descriptor.after"} {
		t.Run(stage, func(t *testing.T) {
			resetSealTestHooks(t)
			s := storeFixture(t)
			w, p := preparePoint(t, s)
			staged := p
			staged.State = "pending"
			staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
			if err := s.StageSealing(w.ID, staged); err != nil {
				t.Fatal(err)
			}
			s.step = func(name string) error {
				if name == stage {
					return errors.New("tail-fault")
				}
				return nil
			}
			if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); err == nil {
				t.Fatalf("expected fault at %s", stage)
			}
			s.step = nil
			if _, err := s.Recover(context.Background()); err != nil {
				t.Fatalf("Recover after %s: %v", stage, err)
			}
			sealing, err := s.SealingWork()
			if err != nil || len(sealing) != 1 {
				t.Fatalf("SealingWork after %s = %+v, %v", stage, sealing, err)
			}
			if sealing[0].Check.Reason != SealingReasonTransferConfirmed {
				t.Fatalf("transfer_confirmed lost after %s: got reason=%q", stage, sealing[0].Check.Reason)
			}
		})
	}
}

func TestSealPass1SyncConcurrencyStrictlyEnforcedIncludingRootPlists(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			resetSealTestHooks(t)
			s := storeFixture(t)
			w, p := preparePoint(t, s)
			for _, plist := range []string{"Status.plist", "Manifest.plist"} {
				if err := os.WriteFile(filepath.Join(w.Directory, plist), []byte("plist-body"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 12; i++ {
				if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf("f-%02d.dat", i)), []byte("body"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var active, peak atomic.Int32
			fileSyncHook = func(_ *os.File, relPath string) error {
				if relPath == "." {
					return nil
				}
				cur := active.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(8 * time.Millisecond)
				active.Add(-1)
				return nil
			}
			if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{SyncConcurrency: limit}); err != nil {
				t.Fatalf("CommitWithOptions(limit=%d): %v", limit, err)
			}
			if int(peak.Load()) > limit {
				t.Fatalf("peak fsync concurrency %d exceeded configured limit %d", peak.Load(), limit)
			}
		})
	}
}

func TestSealPass2AndRecoverAcceptBackslashFilenameOnUnix(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("backslash is path separator on Windows")
	}
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	if err := os.WriteFile(filepath.Join(w.Directory, `legacy\backslash.dat`), []byte("legacy-data"), 0600); err != nil {
		t.Fatal(err)
	}
	// 注入 ready.after 故障，验证 Recover(ready) 经新 Pass 2 完整复核并发布含反斜杠文件名的 v2 事务。
	s.step = func(stage string) error {
		if stage == "ready.after" {
			return errors.New("crash-after-ready")
		}
		return nil
	}
	if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{}); err == nil {
		t.Fatal("expected fault at ready.after")
	}
	s.step = nil
	report, err := s.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover(ready) with backslash filename failed: %v", err)
	}
	if len(report.Recovered) != 1 || report.Recovered[0] != w.ID {
		t.Fatalf("unexpected recovery report: %+v", report)
	}
}

func TestSealPass2VerifyingProgressExcludesUnbackFiles(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf("orig-%d.dat", i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.Directory, fmt.Sprintf(".iosbackup-unback-%d", i)), []byte("ignored"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(w.Directory, "_unback_"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Directory, "_unback_", "nested.dat"), []byte("ignored"), 0600); err != nil {
		t.Fatal(err)
	}
	var lastVerify CommitProgress
	var sawVerify bool
	_, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{
		Progress: func(pg CommitProgress) {
			if pg.Phase == "verifying" {
				sawVerify = true
				lastVerify = pg
				if pg.SyncedFiles > pg.ScannedFiles {
					t.Errorf("verifying SyncedFiles (%d) exceeded ScannedFiles (%d)", pg.SyncedFiles, pg.ScannedFiles)
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawVerify || lastVerify.ScannedFiles != 3 || lastVerify.SyncedFiles != 3 {
		t.Fatalf("expected verifying 3/3 (Info.plist + 2 orig), got saw=%v %+v", sawVerify, lastVerify)
	}
}

func TestCommitReverifiesLiveWorkSourceBeforeIntentAndRollsBackCleanly(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	staged := p
	staged.State = "pending"
	staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
	if err := s.StageSealing(w.ID, staged); err != nil {
		t.Fatal(err)
	}
	swapped := filepath.Join(t.TempDir(), "swapped-work")
	if err := os.MkdirAll(filepath.Join(swapped, "PHONE"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swapped, "PHONE", "Info.plist"), []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	backupOrig := filepath.Join(t.TempDir(), "orig-work")
	s.step = func(stage string) error {
		if stage == "verify.after" {
			// 在 Pass 2 之后、intent 之前替换活路径 work/<id>，verifyLiveWorkSource 必须拦截并干净还原 origTx。
			if err := os.Rename(w.Parent, backupOrig); err != nil {
				return err
			}
			return os.Rename(swapped, w.Parent)
		}
		return nil
	}
	_, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{})
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("expected ErrChanged when work dir swapped before intent, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(s.path, "objects", w.ID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("swapped work directory was published to objects/: %v", statErr)
	}
	// 库未进入 uncertain，且 origTx（transfer_confirmed）已被干净还原。
	sealing, sErr := s.SealingWork()
	if sErr != nil || len(sealing) != 1 || sealing[0].Check.Reason != SealingReasonTransferConfirmed {
		t.Fatalf("expected clean rollback to transfer_confirmed without ErrUncertain, got %+v, %v", sealing, sErr)
	}
}

func TestResumeCommitAcceptsLegacyPreSyncBytesKnownSealingAsPending(t *testing.T) {
	resetSealTestHooks(t)
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	// 构造 PR 1 / v1.6.0 在 syncTree 前写出的 BytesKnown=true, Reason="" 的 sealing 事务。
	legacy := s.prepareCommitPoint(w.ID, "job-legacy", p)
	legacy.Bytes, legacy.BytesKnown = 123, true
	legacy.State = "normal"
	legacy.Check = Check{State: "passed", Scope: "quick", CheckedAt: legacy.CompletedAt}
	tx := transaction{Schema: 1, ID: w.ID, StoreID: s.identity.ID, JobID: "job-legacy", Phase: "sealing", Point: &legacy}
	if err := s.saveTransaction(tx); err != nil {
		t.Fatal(err)
	}
	published, err := s.ResumeCommit(context.Background(), w.ID, ResumePatch{
		Generation: p.Generation,
		State:      "pending",
		Check:      Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferUnconfirmed, CheckedAt: p.CompletedAt},
	}, CommitOptions{})
	if err != nil {
		t.Fatalf("ResumeCommit must accept legacy BytesKnown=true sealing tx as pending, got %v", err)
	}
	if published.State != "pending" {
		t.Fatalf("published.State = %q, want pending", published.State)
	}
}

func BenchmarkSealCommitConcurrency(b *testing.B) {
	for _, concurrency := range []int{1, 2, 4} {
		b.Run(fmt.Sprintf("concurrency_%d", concurrency), func(b *testing.B) {
			for iter := 0; iter < b.N; iter++ {
				b.StopTimer()
				id, err := NewID()
				if err != nil {
					b.Fatal(err)
				}
				s, err := Create(filepath.Join(b.TempDir(), "store"), "PHONE", id, time.Now())
				if err != nil {
					b.Fatal(err)
				}
				w, err := s.NewWork("bench-job")
				if err != nil {
					b.Fatal(err)
				}
				if err := os.Mkdir(w.Directory, 0700); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(w.Directory, "Info.plist"), []byte("bench"), 0600); err != nil {
					b.Fatal(err)
				}
				for i := 0; i < 400; i++ {
					dir := filepath.Join(w.Directory, fmt.Sprintf("%02x", i%16))
					if err := os.MkdirAll(dir, 0700); err != nil {
						b.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f-%04d", i)), []byte("payload-bytes"), 0600); err != nil {
						b.Fatal(err)
					}
				}
				gen, _ := NewID()
				epoch, _ := NewID()
				now := time.Now().UTC()
				p := Point{
					Generation:  Generation{ID: gen, Kind: "unencrypted", CreatedAt: now},
					EpochID:     epoch,
					CompletedAt: now,
					Day:         now.Format("2006-01-02"),
					Timezone:    "UTC",
					State:       "normal",
					Check:       Check{State: "passed", Scope: "quick", CheckedAt: now},
				}

				b.StartTimer()
				if _, err := s.CommitWithOptions(context.Background(), w.ID, p, CommitOptions{SyncConcurrency: concurrency}); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				_ = s.Close()
			}
		})
	}
}
