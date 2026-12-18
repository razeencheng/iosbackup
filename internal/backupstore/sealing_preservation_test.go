package backupstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreStageSealingPreservesAndBlocksAbort(t *testing.T) {
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	p.State = "pending"
	p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}

	if err := s.StageSealing(w.ID, p); err != nil {
		t.Fatalf("StageSealing: %v", err)
	}

	tx, err := s.readTransaction(w.ID)
	if err != nil {
		t.Fatalf("readTransaction: %v", err)
	}
	if tx.Phase != "sealing" || tx.Point == nil {
		t.Fatalf("unexpected tx after StageSealing: %+v", tx)
	}
	if tx.Point.State != "pending" || tx.Point.Bytes != 0 || tx.Point.BytesKnown {
		t.Fatalf("unexpected staged point: %+v", tx.Point)
	}

	uncommitted, err := s.UncommittedWork()
	if err != nil {
		t.Fatalf("UncommittedWork: %v", err)
	}
	if len(uncommitted) != 0 {
		t.Fatalf("sealing work leaked into UncommittedWork: %v", uncommitted)
	}

	sealing, err := s.SealingWork()
	if err != nil {
		t.Fatalf("SealingWork: %v", err)
	}
	if len(sealing) != 1 || sealing[0].ID != w.ID || sealing[0].EpochID != p.EpochID {
		t.Fatalf("unexpected SealingWork: %+v", sealing)
	}

	if err := s.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("AbortWork on sealing must return ErrConflict, got %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(w.Directory, "Info.plist")); err != nil || string(data) != "original" {
		t.Fatalf("payload damaged after rejected AbortWork: %v %q", err, string(data))
	}

	// 验证落盘格式可被重启恢复（且保持 v1.6.0 兼容的 sealing schema），并继续保留副本与拦截 AbortWork。
	path, id := s.path, s.identity.ID
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restart, err := Open(path, "PHONE", id)
	if err != nil {
		t.Fatalf("Open after restart: %v", err)
	}
	defer restart.Close()
	if _, err := restart.Recover(context.Background()); err != nil {
		t.Fatalf("Recover after StageSealing: %v", err)
	}
	if ids, err := restart.UncommittedWork(); err != nil || len(ids) != 0 {
		t.Fatalf("UncommittedWork after restart = %v, %v", ids, err)
	}
	if points, err := restart.SealingWork(); err != nil || len(points) != 1 || points[0].ID != w.ID {
		t.Fatalf("SealingWork after restart = %+v, %v", points, err)
	}
	if err := restart.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("AbortWork after restart must return ErrConflict, got %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(w.Directory, "Info.plist")); err != nil || string(data) != "original" {
		t.Fatalf("payload missing after restart: %v %q", err, string(data))
	}
}

func TestStoreCommitFromStageSealingPublishesWithRealBytes(t *testing.T) {
	s := storeFixture(t)
	w, p := preparePoint(t, s)
	staged := p
	staged.State = "pending"
	staged.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}

	if err := s.StageSealing(w.ID, staged); err != nil {
		t.Fatalf("StageSealing: %v", err)
	}

	// 重复 StageSealing 必须拒绝。
	if err := s.StageSealing(w.ID, staged); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate StageSealing = %v, want ErrConflict", err)
	}

	// 不同 EpochID 的 Commit 必须拒绝。
	wrongEpoch := p
	wrongEpoch.EpochID = "00000000000000000000000000000001"
	if _, err := s.Commit(context.Background(), w.ID, wrongEpoch); !errors.Is(err, ErrConflict) {
		t.Fatalf("Commit with wrong epoch = %v, want ErrConflict", err)
	}

	committed, err := s.Commit(context.Background(), w.ID, p)
	if err != nil {
		t.Fatalf("Commit after StageSealing: %v", err)
	}
	if !committed.BytesKnown || committed.Bytes <= 0 || committed.State != "normal" {
		t.Fatalf("unexpected committed point: %+v", committed)
	}
	if sealing, err := s.SealingWork(); err != nil || len(sealing) != 0 {
		t.Fatalf("SealingWork after Commit = %+v, %v", sealing, err)
	}
	lease, err := s.Acquire(committed.ID)
	if err != nil {
		t.Fatalf("Acquire committed point: %v", err)
	}
	defer lease.Close()
	data, err := readLeaseFile(lease, "Info.plist")
	if err != nil || string(data) != "original" {
		t.Fatalf("committed payload mismatch: %v %q", err, string(data))
	}
}

func TestStoreCommitPreWalkSealingAndWalkCancelPreservesWork(t *testing.T) {
	t.Run("StageSealing followed by cancelled Commit preserves sealing without poisoning store", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		staged := p
		staged.State = "pending"
		staged.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, staged); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.Commit(ctx, w.ID, p); !errors.Is(err, context.Canceled) {
			t.Fatalf("Commit with cancelled ctx = %v, want context.Canceled", err)
		}
		// 取消不应污染 Store.uncertain，且 sealing 意图仍在，可保护副本不被回收。
		sealing, err := s.SealingWork()
		if err != nil {
			t.Fatalf("SealingWork must remain readable without Recover: %v", err)
		}
		if len(sealing) != 1 || sealing[0].ID != w.ID || sealing[0].BytesKnown {
			t.Fatalf("unexpected SealingWork: %+v", sealing)
		}
		if ids, err := s.UncommittedWork(); err != nil || len(ids) != 0 {
			t.Fatalf("UncommittedWork = %v, %v", ids, err)
		}
		if err := s.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("AbortWork after cancelled commit = %v, want ErrConflict", err)
		}
		if data, err := os.ReadFile(filepath.Join(w.Directory, "Info.plist")); err != nil || string(data) != "original" {
			t.Fatalf("payload damaged: %v %q", err, string(data))
		}
	})

	t.Run("direct Commit from work cancelled before intent stays work for migration retry", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.Commit(ctx, w.ID, p); !errors.Is(err, context.Canceled) {
			t.Fatalf("Commit with cancelled ctx = %v, want context.Canceled", err)
		}
		// 未经 StageSealing 的导入任务取消后保持 phase=work，允许回收并重试导入。
		if sealing, err := s.SealingWork(); err != nil || len(sealing) != 0 {
			t.Fatalf("SealingWork must stay empty, got %+v (%v)", sealing, err)
		}
		if ids, err := s.UncommittedWork(); err != nil || len(ids) != 1 || ids[0] != w.ID {
			t.Fatalf("UncommittedWork = %v (%v), want [%s]", ids, err, w.ID)
		}
		if err := s.AbortWork(context.Background(), w.ID); err != nil {
			t.Fatalf("AbortWork on cancelled migration work: %v", err)
		}
	})

	t.Run("StageSealing fault sealing.before leaves payload intact and marks store uncertain", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p.State = "pending"
		p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		failed := false
		s.step = func(name string) error {
			if name == "sealing.before" && !failed {
				failed = true
				return errors.New("injected ENOSPC before sealing rename")
			}
			return nil
		}
		if err := s.StageSealing(w.ID, p); !errors.Is(err, ErrUncertain) || !failed {
			t.Fatalf("StageSealing sealing.before = %v (failed=%v), want ErrUncertain", err, failed)
		}
		s.step = nil
		if data, err := os.ReadFile(filepath.Join(w.Directory, "Info.plist")); err != nil || string(data) != "original" {
			t.Fatalf("payload damaged after sealing.before fault: %v %q", err, string(data))
		}
	})

	t.Run("StageSealing fault sealing.after preserves sealing across restart", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p.State = "pending"
		p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		failed := false
		s.step = func(name string) error {
			if name == "sealing.after" && !failed {
				failed = true
				return errors.New("injected failure after sealing")
			}
			return nil
		}
		if err := s.StageSealing(w.ID, p); !errors.Is(err, ErrUncertain) || !failed {
			t.Fatalf("StageSealing sealing.after = %v (failed=%v), want ErrUncertain", err, failed)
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
			t.Fatalf("Recover after sealing.after: %v", err)
		}
		if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 1 || sealing[0].ID != w.ID {
			t.Fatalf("SealingWork after sealing.after = %+v, %v", sealing, err)
		}
		if err := restart.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("AbortWork after sealing.after = %v, want ErrConflict", err)
		}
	})

	for _, stage := range []string{"intent.before", "intent.after", "data.before", "data.after", "verify.before", "verify.after"} {
		t.Run("fault_"+stage, func(t *testing.T) {
			s := storeFixture(t)
			w, p := preparePoint(t, s)
			if stage != "intent.after" {
				staged := p
				staged.State = "pending"
				staged.Check = Check{State: "unavailable", Scope: "quick", Reason: SealingReasonTransferConfirmed, CheckedAt: p.CompletedAt}
				if err := s.StageSealing(w.ID, staged); err != nil {
					t.Fatal(err)
				}
			}
			failed := false
			s.step = func(name string) error {
				if name == stage && !failed {
					failed = true
					return errors.New("injected failure")
				}
				return nil
			}
			if _, err := s.Commit(context.Background(), w.ID, p); err == nil || !failed {
				t.Fatalf("fault %s not reached: %v", stage, err)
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
			if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 1 || sealing[0].ID != w.ID {
				t.Fatalf("SealingWork after %s = %+v, %v", stage, sealing, err)
			}
			if ids, err := restart.UncommittedWork(); err != nil || len(ids) != 0 {
				t.Fatalf("UncommittedWork after %s = %v, %v", stage, ids, err)
			}
			if err := restart.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrConflict) {
				t.Fatalf("AbortWork after %s = %v, want ErrConflict", stage, err)
			}
			if data, err := os.ReadFile(filepath.Join(w.Directory, "Info.plist")); err != nil || string(data) != "original" {
				t.Fatalf("payload lost after %s: %v %q", stage, err, string(data))
			}
		})
	}
}

func TestStoreRecoverCleansEmptyV160SealingTombstone(t *testing.T) {
	t.Run("missing work and missing descriptor cleans tombstone", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p.State = "pending"
		p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, p); err != nil {
			t.Fatal(err)
		}
		// 模拟 v1.6.0 AbortWork 先删 work/<id>、尚未删 transactions/<id>.json 时崩溃后升级。
		if err := os.RemoveAll(w.Parent); err != nil {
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
		report, err := restart.Recover(context.Background())
		if err != nil {
			t.Fatalf("Recover empty sealing tombstone: %v", err)
		}
		if len(report.Recovered) != 1 || report.Recovered[0] != w.ID {
			t.Fatalf("expected tombstone %s in Recovered, got %+v", w.ID, report)
		}
		if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 0 {
			t.Fatalf("SealingWork after tombstone cleanup = %+v, %v", sealing, err)
		}
		if _, err := os.Stat(filepath.Join(path, "transactions", w.ID+".json")); !os.IsNotExist(err) {
			t.Fatalf("tombstone transaction file still exists: %v", err)
		}
	})

	t.Run("missing work with existing descriptor returns ErrUncertain", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p.State = "pending"
		p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, p); err != nil {
			t.Fatal(err)
		}
		staged := s.prepareCommitPoint(w.ID, "test-job", p)
		if err := s.writeJSON(filepath.Join("descriptors", w.ID+".json"), staged); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(w.Parent); err != nil {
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
		if _, err := restart.Recover(context.Background()); !errors.Is(err, ErrUncertain) {
			t.Fatalf("Recover missing work with descriptor = %v, want ErrUncertain", err)
		}
	})
}

func TestStoreWorkStrayDescriptorRejectedByAbortAndRecover(t *testing.T) {
	t.Run("work with stray descriptor", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p = s.prepareCommitPoint(w.ID, "test-job", p)
		descPath := filepath.Join(s.path, "descriptors", w.ID+".json")
		if err := s.writeJSON(filepath.Join("descriptors", w.ID+".json"), p); err != nil {
			t.Fatal(err)
		}
		if err := s.AbortWork(context.Background(), w.ID); !errors.Is(err, ErrUncertain) {
			t.Fatalf("AbortWork with stray descriptor = %v, want ErrUncertain", err)
		}
		if _, err := os.Stat(filepath.Join(w.Directory, "Info.plist")); err != nil {
			t.Fatalf("work payload was deleted despite stray descriptor: %v", err)
		}
		if _, err := os.Stat(descPath); err != nil {
			t.Fatalf("stray descriptor was deleted: %v", err)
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
		if _, err := restart.Recover(context.Background()); !errors.Is(err, ErrUncertain) {
			t.Fatalf("Recover must reject stray descriptor for work phase, got %v", err)
		}
	})

	t.Run("sealing with descriptor recovers cleanly", func(t *testing.T) {
		s := storeFixture(t)
		w, p := preparePoint(t, s)
		p.State = "pending"
		p.Check = Check{State: "unavailable", Scope: "quick", Reason: "commit_pending", CheckedAt: p.CompletedAt}
		if err := s.StageSealing(w.ID, p); err != nil {
			t.Fatal(err)
		}
		staged := s.prepareCommitPoint(w.ID, "test-job", p)
		if err := s.writeJSON(filepath.Join("descriptors", w.ID+".json"), staged); err != nil {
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
			t.Fatalf("Recover must accept descriptor for sealing phase, got %v", err)
		}
		if sealing, err := restart.SealingWork(); err != nil || len(sealing) != 1 || sealing[0].ID != w.ID {
			t.Fatalf("SealingWork after restart = %+v, %v", sealing, err)
		}
	})
}
