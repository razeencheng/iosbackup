package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
)

func abundantWarmCapacity(string) (backupstore.Capacity, error) {
	return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
}

func TestWarmWorkdirHitPreservesJobIDAndSkipsColdCopy(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	// First backup establishes a normal baseline point.
	var firstDest string
	historyCommand(t, app, "finished", "v1", 0, &firstDest)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	// Synchronously run background warmup for the device.
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected warm workdir entry to be ready after warmup")
	}

	// Second backup must claim the exact pre-warmed work directory and preserve job2.id.
	var secondDest string
	historyCommand(t, app, "finished", "v2", 0, &secondDest)
	job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job2); err != nil {
		t.Fatal(err)
	}

	if filepath.Base(secondDest) != entry.WorkID {
		t.Fatalf("second backup used workdir %q, want pre-warmed %q", filepath.Base(secondDest), entry.WorkID)
	}

	points := historyPoints(t, app)
	saved, ok := points[entry.WorkID]
	if !ok {
		t.Fatalf("expected committed point ID %q in store", entry.WorkID)
	}
	if saved.JobID != job2.id {
		t.Fatalf("committed point JobID = %q, want real job ID %q", saved.JobID, job2.id)
	}

	// Confirm the warm entry was consumed and no sidecar JSON exists in configs dir.
	if _, stillReady := app.warmController().peekReady("CONTROL"); stillReady {
		t.Fatal("warm work entry should be consumed after claim")
	}
	if _, err := os.Stat(filepath.Join(app.paths.ConfigsRoot, "history-warm.json")); !os.IsNotExist(err) {
		t.Fatalf("ephemeral warmup must never create history-warm.json, stat err=%v", err)
	}
}

func TestWarmWorkdirAutoSkipsNonReflinkAndFailClosedCapacity(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	// Mode "auto" when probe returns false must skip warmup cleanly.
	app.runtimeConfig.WarmWorkdirMode = "auto"
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("auto mode must skip warmup when clone/reflink is unsupported")
	}

	// Mode "auto" when capacity is unknown (fail-closed) must skip warmup even if probe claims true.
	app.warmController().reset()
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return true, nil }
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{BytesKnown: false}, nil
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("warmup must fail-closed when capacity is unknown")
	}

	// Mode "auto" when capacity probe errors must skip warmup.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{}, errors.New("statfs unavailable")
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("warmup must fail-closed when capacity query errors")
	}

	// Mode "always" with low disk space (< 20 GiB reserve) must skip warmup.
	app.warmController().reset()
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.runtimeConfig.WarmMinFreeBytes = 20 << 30
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 5 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("always mode must skip warmup when free headroom is below reserve")
	}

	// Mode "always" with low free inodes must skip warmup.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1000, InodesKnown: true}, nil
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("always mode must skip warmup when free inodes are low")
	}

	// Mode "always" with abundant space and inodes must succeed.
	preBackupStorageCapacity = abundantWarmCapacity
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); !ok {
		t.Fatal("always mode with sufficient headroom must prepare warm workdir")
	}
}

func TestWarmWorkdirTamperedMetadataFallsBackToColdCopy(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm workdir")
	}

	// Tamper Info.plist inside the warmed work directory.
	store, err := app.backupStorage.store(entry.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := store.WorkLocation(entry.WorkID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loc.Directory, "Info.plist"), []byte("<plist><dict><key>Tampered</key><true/></dict></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Next backup must detect fingerprint change, abort the tampered workdir, and succeed via cold copy.
	var secondDest string
	historyCommand(t, app, "finished", "v2", 0, &secondDest)
	job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job2); err != nil {
		t.Fatalf("fallback cold backup failed: %v", err)
	}
	if filepath.Base(secondDest) == entry.WorkID {
		t.Fatal("tampered warm workdir must NOT be reused")
	}
	if _, err := os.Stat(loc.Parent); !os.IsNotExist(err) {
		t.Fatalf("tampered warm workdir should be aborted and removed, stat err=%v", err)
	}
}

func TestWarmWorkdirReclaimedOnSimulatedRestart(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm workdir")
	}
	storePath, ok := app.backupStorage.storePath(entry.StoreID)
	if !ok {
		t.Fatal("storePath missing")
	}
	warmParent := filepath.Join(storePath, "work", entry.WorkID)
	if _, err := os.Stat(warmParent); err != nil {
		t.Fatalf("expected warm workdir on disk before restart: %v", err)
	}

	// Close current storage and run recoverBackupStorage to simulate container restart.
	app.closeBackupIndex()
	if err := app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	if err := app.recoverBackupStorage(context.Background()); err != nil {
		t.Fatalf("recoverBackupStorage after simulated restart: %v", err)
	}
	if _, err := os.Stat(warmParent); !os.IsNotExist(err) {
		t.Fatalf("simulated restart must reclaim orphaned warm workdir, stat err=%v", err)
	}
}

func TestWarmWorkdirCheckInProgressPreservesPendingAndHistoryPointInUse(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	// 等待备后异步索引扫描退出并释放读租约，避免与后续精确 LeaseCount 断言竞争。
	app.closeBackupIndex()

	// While checkInProgress is true (automatic backup unwinding), prepareWarmWorkForDevice must preserve pending.
	app.mu.Lock()
	app.checkInProgress["CONTROL"] = true
	app.mu.Unlock()
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	w := app.warmController()
	w.mu.Lock()
	stillPending := w.pending["CONTROL"]
	w.mu.Unlock()
	if !stillPending {
		t.Fatal("expected checkInProgress deferral to preserve pending warm intent")
	}
	app.mu.Lock()
	delete(app.checkInProgress, "CONTROL")
	app.mu.Unlock()

	// Verify historyPointInUse ignores a single read lease held exclusively by preemptible background warmup.
	points := historyPoints(t, app)
	var latest backupstore.Point
	for _, pt := range points {
		latest = pt
	}
	store, err := app.backupStorage.store(latest.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.Acquire(latest.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	// With real external lease only -> in_use must be true.
	used, err := app.historyPointInUse(store, latest)
	if err != nil || !used {
		t.Fatalf("expected in_use=true for non-warm lease, got used=%v err=%v", used, err)
	}

	// Preemptible warmup lease alone -> in_use must be false so UI buttons stay usable.
	lease.Close()
	warmLease, err := store.AcquirePreemptible(latest.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer warmLease.Close()
	used, err = app.historyPointInUse(store, latest)
	if err != nil || used {
		t.Fatalf("expected in_use=false when single lease belongs to preemptible warmup, got used=%v err=%v", used, err)
	}

	// Concurrent external lease + preemptible warmup lease -> atomic ExternalInUse must return true.
	lease2, err := store.Acquire(latest.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease2.Close()
	used, err = app.historyPointInUse(store, latest)
	if err != nil || !used {
		t.Fatalf("expected in_use=true when external lease coexists with warmup, got used=%v err=%v", used, err)
	}
}

func TestWarmWorkdirPreemptAndLoopConcurrencyRaceFree(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	loopCtx, loopCancel := context.WithCancel(context.Background())
	var loopWG sync.WaitGroup
	loopWG.Add(1)
	go func() {
		defer loopWG.Done()
		app.historyWarmupLoop(loopCtx)
	}()
	defer func() {
		loopCancel()
		loopWG.Wait()
	}()

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.closeBackupIndex()

	// Trigger rapid schedule + blockAndPreempt + Recover cycles under -race.
	for i := 0; i < 6; i++ {
		app.warmController().schedule("CONTROL")
		release, err := app.warmController().blockAndPreempt(context.Background(), "CONTROL")
		if err != nil {
			t.Fatalf("blockAndPreempt iter %d: %v", i, err)
		}
		if err := app.backupStorage.recoverDevice(context.Background(), "CONTROL"); err != nil {
			release()
			t.Fatalf("recoverDevice iter %d failed under preemption: %v", i, err)
		}
		release()
		time.Sleep(5 * time.Millisecond)
	}

	// Trigger schedule and wait for background loop to produce a warm workdir.
	app.warmController().schedule("CONTROL")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := app.warmController().peekReady("CONTROL"); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := app.warmController().peekReady("CONTROL"); !ok {
		t.Fatal("expected historyWarmupLoop to warm workdir automatically")
	}

	// Invalidate even with an already-cancelled caller ctx (via abortWarmEntry WithoutCancel) and confirm workdir is aborted.
	entry, _ := app.warmController().peekReady("CONTROL")
	cancelledCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	if popped, had := app.warmController().popReady("CONTROL"); had {
		app.abortWarmEntry(cancelledCtx, popped)
	}
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("ready warm workdir must be cleared after invalidation")
	}
	store, err := app.backupStorage.store(entry.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WorkLocation(entry.WorkID); err == nil {
		t.Fatal("invalidated warm workdir must be aborted in store")
	}
}

func TestWarmWorkdirLoopNoBusySpinAndServesOtherDevicesDuringCheckInProgress(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.closeBackupIndex()

	// "AAA" sorts alphabetically before "CONTROL" and is held in checkInProgress.
	// One wakeup must skip "AAA" after a single attempt (keeping it pending without busy-spinning)
	// and proceed to warm "CONTROL".
	app.mu.Lock()
	app.checkInProgress["AAA"] = true
	app.mu.Unlock()
	defer func() {
		app.mu.Lock()
		delete(app.checkInProgress, "AAA")
		app.mu.Unlock()
	}()

	loopCtx, loopCancel := context.WithCancel(context.Background())
	var loopWG sync.WaitGroup
	loopWG.Add(1)
	go func() {
		defer loopWG.Done()
		app.historyWarmupLoop(loopCtx)
	}()
	defer func() {
		loopCancel()
		loopWG.Wait()
	}()

	w := app.warmController()
	w.schedule("AAA")
	w.schedule("CONTROL")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := w.peekReady("CONTROL"); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := w.peekReady("CONTROL"); !ok {
		t.Fatal("device CONTROL was starved by AAA checkInProgress in historyWarmupLoop")
	}
	w.mu.Lock()
	aaaPending := w.pending["AAA"]
	w.mu.Unlock()
	if !aaaPending {
		t.Fatal("expected AAA to remain pending until checkInProgress completes")
	}
}

func TestWarmWorkdirCapacityCheckedBeforeProbeCloneAndAlwaysEnforcesRequireClone(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "auto"

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.closeBackupIndex()

	// S2: Full disk (< 4 GiB reflink floor) must skip BEFORE invoking ProbeClone (never creating a NewWork transaction).
	var probeCalls int
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) {
		probeCalls++
		return true, nil
	}
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 100 << 20, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if probeCalls != 0 {
		t.Fatalf("ProbeClone must not run when disk space is below minimum floor, got %d calls", probeCalls)
	}

	// Btrfs-style unknown inodes (InodesKnown=false) with abundant bytes MUST still proceed to probe.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 5 << 30, BytesKnown: true, Inodes: 0, InodesKnown: false}, nil
	}
	// W1: always mode with 5 GiB free (< 20 GiB WarmMinFreeBytes) and supportsClone=true must enforce RequireClone=true,
	// so it can never fall back to a physical copy bypassing the 20 GiB physical-copy gate.
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if probeCalls != 1 {
		t.Fatalf("expected Btrfs-style InodesKnown=false with 5 GiB free to reach ProbeClone once, got %d", probeCalls)
	}
	if entry, ok := app.warmController().peekReady("CONTROL"); ok && !entry.Cloned {
		t.Fatalf("always mode bypassed 20 GiB physical-copy gate via clone fallback: %+v", entry)
	}
}

func TestWarmWorkFingerprintHonorsSmallPlistLimitAndEvictReadyWarmWorkdirs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Info.plist", "Status.plist", "Manifest.plist"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 256), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "Manifest.db"), []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	// W12: positive limit < 64 MiB must be strictly enforced rather than silently raised to 64 MiB.
	if _, _, err := warmWorkFingerprint(dir, 128); !errors.Is(err, backupstore.ErrUnsafe) {
		t.Fatalf("expected ErrUnsafe when plist exceeds 128-byte limit, got %v", err)
	}
	if _, _, err := warmWorkFingerprint(dir, 512); err != nil {
		t.Fatalf("expected fingerprint to succeed within 512-byte limit, got %v", err)
	}

	// W2: evictReadyWarmWorkdirs must pop and abort discardable ready warm workdirs.
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }
	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.closeBackupIndex()
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm entry before eviction")
	}
	if evicted := app.evictReadyWarmWorkdirs(context.Background()); evicted != 1 {
		t.Fatalf("evictReadyWarmWorkdirs = %d, want 1", evicted)
	}
	if _, ok := app.warmController().peekReady("CONTROL"); ok {
		t.Fatal("ready warm entry still present after eviction")
	}
	store, err := app.backupStorage.store(entry.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WorkLocation(entry.WorkID); err == nil {
		t.Fatal("evicted warm workdir must be aborted in store")
	}
}

func TestWarmWorkdirChangeDirectoryInvalidatesReadyWork(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app, h, _ := historyHTTPFixture(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm workdir before directory change")
	}

	newDir := filepath.Join(app.paths.BackupsRoot, "moved-volume")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	w := historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
		"backup_directory": newDir,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("save-config directory change failed: %d %s", w.Code, w.Body.String())
	}
	if _, stillReady := app.warmController().peekReady("CONTROL"); stillReady {
		t.Fatal("changing backup_directory must invalidate ready warm workdir")
	}
	store, err := app.backupStorage.store(entry.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WorkLocation(entry.WorkID); err == nil {
		t.Fatal("old volume warm workdir must be aborted after backup_directory change")
	}
}

func TestWarmWorkdirStartupSkipsRewarmWhenReconcileOrReclaimFails(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	// Register a second (old) store on a volume that will go offline before restart.
	offlineDir := filepath.Join(t.TempDir(), "offline-vol")
	if err := os.MkdirAll(offlineDir, 0o700); err != nil {
		t.Fatal(err)
	}
	offlineStoreID, err := app.backupStorage.create(context.Background(), offlineDir, "CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	// Create one warm workdir on the healthy current store, then close and remove the old offline volume.
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(offlineDir); err != nil {
		t.Fatal(err)
	}
	if offlineStoreID == st.StoreID {
		t.Fatal("expected distinct offline store ID")
	}

	// Simulate restart: reconcileHistoryLatest fails because offline store is unavailable.
	// Startup must NOT schedule CONTROL for re-warming so UncommittedWork does not accumulate.
	app.closeBackupIndex()
	if err := app.recoverBackupStorage(context.Background()); err != nil {
		t.Fatalf("recoverBackupStorage: %v", err)
	}
	w := app.warmController()
	w.mu.Lock()
	scheduled := w.pending["CONTROL"]
	w.mu.Unlock()
	if scheduled {
		t.Fatal("device with failed reconcile/reclaim must not be scheduled for startup warmup")
	}
	curStore, err := app.backupStorage.store(st.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	uncommitted, err := curStore.UncommittedWork()
	if err != nil {
		t.Fatal(err)
	}
	if len(uncommitted) != 1 {
		t.Fatalf("UncommittedWork count = %d, want 1 (no extra warm copies created)", len(uncommitted))
	}
}

func TestWarmWorkdirClaimRechecksCapacityAndFailsClosed(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm workdir")
	}
	storePath, ok := app.backupStorage.storePath(entry.StoreID)
	if !ok {
		t.Fatal("missing store path")
	}

	// Keep ConfigsRoot healthy and drop ONLY target storePath to 1 MiB / 2 inodes so execution reaches ensureWarmClaimCapacity.
	var storeCapCalls atomic.Int32
	preBackupStorageCapacity = func(path string) (backupstore.Capacity, error) {
		if path == storePath {
			storeCapCalls.Add(1)
			return backupstore.Capacity{Bytes: 1 << 20, BytesKnown: true, Inodes: 2, InodesKnown: true}, nil
		}
		return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	historyCommand(t, app, "finished", "v2", 0, nil)
	job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	err = app.runBackupJob(job2)
	if !errors.Is(err, backupstore.ErrCapacity) {
		t.Fatalf("expected ErrCapacity when claiming warm workdir with 1 MiB / 2 inodes free, got %v", err)
	}
	if storeCapCalls.Load() == 0 {
		t.Fatal("expected ensureWarmClaimCapacity to query target storePath")
	}
	if _, stillReady := app.warmController().peekReady("CONTROL"); stillReady {
		t.Fatal("warm workdir should be aborted after failed low-space claim")
	}
}

func TestWarmWorkdirBlockedForOtherDevicesDuringForegroundTransfer(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	// Register a second device DEV2.
	app.mu.Lock()
	app.devices["DEV2"] = &device{UDID: "DEV2", Name: "Phone 2", IsOnline: true, BatteryLevel: 90, IsCharging: true, Connection: "USB"}
	app.configs["DEV2"] = &backupConfig{
		UDID:              "DEV2",
		BackupDirectory:   app.paths.BackupsRoot,
		AutoBackupEnabled: false,
		History:           backupstore.Policy{Enabled: true, Count: 2},
	}
	app.mu.Unlock()

	for _, udid := range []string{"CONTROL", "DEV2"} {
		targetUDID := udid
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			writeHistoryBackup(t, filepath.Join(dest, targetUDID), "finished", "v1")
			return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
		}
		job, err := app.beginBackupJob(udid, "", "", false, backupRequest{Mode: "auto"})
		if err != nil {
			t.Fatalf("seed %s: %v", udid, err)
		}
		if err := app.runBackupJob(job); err != nil {
			t.Fatalf("seed run %s: %v", udid, err)
		}
	}

	// Start foreground backup on DEV2 and pause inside transfer command (after prepareBackupHistory has returned).
	inTransfer := make(chan struct{})
	releaseTransfer := make(chan struct{})
	app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
		dest := args[len(args)-1]
		close(inTransfer)
		<-releaseTransfer
		writeHistoryBackup(t, filepath.Join(dest, "DEV2"), "finished", "v2")
		return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
	}

	job2, err := app.beginBackupJob("DEV2", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	done2 := make(chan error, 1)
	go func() { done2 <- app.runBackupJob(job2) }()
	<-inTransfer

	// Attempt to warm CONTROL while DEV2 is actively transferring: must defer (not produce a ready warm copy).
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ready := app.warmController().peekReady("CONTROL"); ready {
		close(releaseTransfer)
		<-done2
		t.Fatal("other device must not warm up while foreground backup is in transfer")
	}

	close(releaseTransfer)
	if err := <-done2; err != nil {
		t.Fatalf("DEV2 backup failed: %v", err)
	}

	// After DEV2 completes, CONTROL warmup succeeds normally.
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ready := app.warmController().peekReady("CONTROL"); !ready {
		t.Fatal("CONTROL should warm up cleanly once foreground backup completes")
	}
}

func TestPrepareHistoryRestoreEvictsReadyWarmOnCapacityError(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); !ok {
		t.Fatal("expected ready warm workdir")
	}

	// Report insufficient capacity while warm workdir is still present; once evicted, capacity becomes abundant.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		if _, stillHasWarm := app.warmController().peekReady("CONTROL"); stillHasWarm {
			return backupstore.Capacity{Bytes: 1 << 20, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		}
		return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	dir, cleanup, err := app.prepareHistoryRestore(context.Background(), "CONTROL", app.paths.BackupsRoot)
	if err != nil {
		t.Fatalf("prepareHistoryRestore should recover after evicting warm workdir, got: %v", err)
	}
	defer cleanup()
	if dir == "" {
		t.Fatal("expected restore directory")
	}
	if _, stillHasWarm := app.warmController().peekReady("CONTROL"); stillHasWarm {
		t.Fatal("ready warm workdir should have been evicted for restore")
	}
}

func TestHistoryPointInUseDoesNotIgnoreExternalLeaseBeforeWarmAcquire(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.closeBackupIndex()

	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	store, err := app.backupStorage.store(st.LatestStore)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pt := snap.Points[st.LatestPoint]

	// Hold an external read lease AND occupy m.slot so warmup pauses before Store.Acquire.
	extLease, err := store.Acquire(pt.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer extLease.Close()
	app.backupStorage.slot <- struct{}{}

	doneWarm := make(chan struct{})
	go func() {
		defer close(doneWarm)
		app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	}()

	// Wait until warmup is registered in running (blocked on m.slot before Acquire).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.warmController().mu.Lock()
		running := app.warmController().running["CONTROL"] != nil
		app.warmController().mu.Unlock()
		if running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	inUse, err := app.historyPointInUse(store, pt)
	<-app.backupStorage.slot
	<-doneWarm
	if err != nil {
		t.Fatalf("historyPointInUse: %v", err)
	}
	if !inUse {
		t.Fatal("historyPointInUse must return true when external lease is held while warmup has not acquired lease yet")
	}
}

func TestDeferredGCRetryDoesNotBroadcastPrematureLocalFailed(t *testing.T) {
	oldCap := preBackupStorageCapacity
	oldPrep := prepareBackupHistoryFrom
	defer func() {
		preBackupStorageCapacity = oldCap
		prepareBackupHistoryFrom = oldPrep
	}()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "off"

	for i := 1; i <= 3; i++ {
		historyCommand(t, app, "finished", fmt.Sprintf("v%d", i), 0, nil)
		job, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.runBackupJob(job); err != nil {
			t.Fatal(err)
		}
	}

	// Ensure there is a GC-eligible point by lowering count to 1 in device state.
	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	st.Count = 1
	if err := app.backupStorage.saveDevice("CONTROL", st); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.configs["CONTROL"].History.Count = 1
	app.mu.Unlock()

	var observedPhases []string
	var phaseMu sync.Mutex
	attempts := 0
	prepareBackupHistoryFrom = func(m *backupStorage, ctx context.Context, id, jobID, sourceID, baseline string, options backupstore.CopyOptions) (backupstore.Work, backupstore.CopyReport, error) {
		attempts++
		origProgress := options.Progress
		options.Progress = func(r backupstore.CopyReport) {
			if origProgress != nil {
				origProgress(r)
			}
			app.mu.RLock()
			ph := app.backupProgress["CONTROL"].Phase
			app.mu.RUnlock()
			phaseMu.Lock()
			observedPhases = append(observedPhases, ph)
			phaseMu.Unlock()
		}
		if attempts == 1 {
			if options.Progress != nil {
				options.Progress(backupstore.CopyReport{Phase: "copying", Bytes: 10})
				options.Progress(backupstore.CopyReport{Phase: "failed"})
			}
			return backupstore.Work{}, backupstore.CopyReport{Phase: "failed"}, syscall.ENOSPC
		}
		return m.prepareFrom(ctx, id, jobID, sourceID, baseline, options)
	}

	historyCommand(t, app, "finished", "v4", 0, nil)
	job, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job); err != nil {
		t.Fatalf("backup with deferred GC retry failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	phaseMu.Lock()
	defer phaseMu.Unlock()
	for _, ph := range observedPhases {
		if ph == "local_failed" {
			t.Fatalf("must not broadcast local_failed during recoverable capacity retry, phases=%v", observedPhases)
		}
	}
}

func TestBeginBackupJobDoesNotBlockOnWarmCleanupAndStopCancelsPreemptWait(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight warmup whose cleanup takes a long time even after cancellation.
	w := app.warmController()
	warmCancelled := make(chan struct{})
	releaseWarmDone := make(chan struct{})
	fakeRun := &warmRun{
		cancel: func() {
			select {
			case <-warmCancelled:
			default:
				close(warmCancelled)
			}
		},
		done: make(chan struct{}),
	}
	w.mu.Lock()
	w.running["CONTROL"] = fakeRun
	w.mu.Unlock()
	go func() {
		<-releaseWarmDone
		w.mu.Lock()
		if w.running["CONTROL"] == fakeRun {
			delete(w.running, "CONTROL")
		}
		w.mu.Unlock()
		close(fakeRun.done)
	}()

	// beginBackupJob must return immediately without blocking on fakeRun.done.
	beginDone := make(chan *backupJob, 1)
	beginErr := make(chan error, 1)
	go func() {
		j, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil {
			beginErr <- err
			return
		}
		beginDone <- j
	}()

	var job2 *backupJob
	select {
	case err := <-beginErr:
		close(releaseWarmDone)
		t.Fatalf("beginBackupJob failed: %v", err)
	case job2 = <-beginDone:
	case <-time.After(2 * time.Second):
		close(releaseWarmDone)
		t.Fatal("beginBackupJob blocked indefinitely waiting for warm cleanup")
	}

	// runBackupJob cancels warmup and waits under stoppable job.ctx; cancelling job2 exits immediately.
	runErr := make(chan error, 1)
	go func() { runErr <- app.runBackupJob(job2) }()
	select {
	case <-warmCancelled:
	case <-time.After(2 * time.Second):
		close(releaseWarmDone)
		t.Fatal("runBackupJob did not cancel in-flight warmup")
	}
	job2.cancel(errBackupStoppedByUser)
	select {
	case err := <-runErr:
		if !errors.Is(err, errBackupStoppedByUser) {
			close(releaseWarmDone)
			t.Fatalf("runBackupJob err = %v, want errBackupStoppedByUser", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseWarmDone)
		t.Fatal("stopping backup job did not unblock preemption wait")
	}
	close(releaseWarmDone)
}

func TestWarmWorkdirReclaimBlockedPersistsAcrossFailedFinishBackupJob(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}

	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	store, err := app.backupStorage.store(st.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	// Create a locked uncommitted workdir simulating a surviving external writer across restart.
	lockedWork, err := store.NewWork("surviving-writer")
	if err != nil {
		t.Fatal(err)
	}
	lockFD, err := store.HoldWorkWriter(lockedWork.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFD.Close()

	// Next foreground backup fails in reclaimHistoryWork (ErrBusy); finishBackupJob must NOT schedule or permit warmup.
	job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job2); !errors.Is(err, backupstore.ErrBusy) {
		t.Fatalf("expected ErrBusy from locked work reclaim, got %v", err)
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ready := app.warmController().peekReady("CONTROL"); ready {
		t.Fatal("device with failed reclaim must remain blocked from warming up")
	}
	uncommitted, err := store.UncommittedWork()
	if err != nil {
		t.Fatal(err)
	}
	if len(uncommitted) != 1 {
		t.Fatalf("UncommittedWork = %d, want 1", len(uncommitted))
	}
}

func TestDisableHistoryEvictsOtherDeviceWarmWorkdirOnCapacityError(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	app.mu.Lock()
	app.devices["DEV2"] = &device{UDID: "DEV2", Name: "Phone 2", IsOnline: true, BatteryLevel: 90, IsCharging: true, Connection: "USB"}
	app.configs["DEV2"] = &backupConfig{
		UDID:              "DEV2",
		BackupDirectory:   app.paths.BackupsRoot,
		AutoBackupEnabled: false,
		History:           backupstore.Policy{Enabled: true, Count: 2},
	}
	app.mu.Unlock()

	for _, udid := range []string{"CONTROL", "DEV2"} {
		targetUDID := udid
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			writeHistoryBackup(t, filepath.Join(dest, targetUDID), "finished", "v1")
			return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
		}
		job, err := app.beginBackupJob(udid, "", "", false, backupRequest{Mode: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.runBackupJob(job); err != nil {
			t.Fatal(err)
		}
	}

	// Warm CONTROL on the shared volume.
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ok := app.warmController().peekReady("CONTROL"); !ok {
		t.Fatal("expected CONTROL warm workdir")
	}

	// Simulate shared volume having enough headroom for metadata writes (>16 MiB) only after CONTROL warm is evicted,
	// or below threshold until CONTROL warm is evicted during DEV2 history disable transition.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		if _, hasWarm := app.warmController().peekReady("CONTROL"); hasWarm {
			return backupstore.Capacity{Bytes: 1 << 20, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		}
		return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}

	st2, err := app.backupStorage.deviceState("DEV2")
	if err != nil {
		t.Fatal(err)
	}
	job := &backupJob{
		id:     "bkp-disable-dev2",
		udid:   "DEV2",
		ctx:    context.Background(),
		config: cloneBackupConfig(app.configs["DEV2"]),
	}
	if _, err := app.disableBackupHistory(context.Background(), job, app.paths.BackupsRoot, st2); err != nil {
		t.Fatalf("disableBackupHistory should evict CONTROL warm workdir and succeed, got %v", err)
	}
	if _, stillHasWarm := app.warmController().peekReady("CONTROL"); stillHasWarm {
		t.Fatal("expected CONTROL warm workdir to be evicted during DEV2 history disable")
	}
}

func TestWarmWorkdirClaimRejectsUnknownBytesCapacity(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "always"
	app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

	historyCommand(t, app, "finished", "v1", 0, nil)
	job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runBackupJob(job1); err != nil {
		t.Fatal(err)
	}
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	entry, ok := app.warmController().peekReady("CONTROL")
	if !ok {
		t.Fatal("expected ready warm workdir")
	}
	storePath, ok := app.backupStorage.storePath(entry.StoreID)
	if !ok {
		t.Fatal("missing store path")
	}

	var storeCapCalls atomic.Int32
	preBackupStorageCapacity = func(path string) (backupstore.Capacity, error) {
		if path == storePath {
			storeCapCalls.Add(1)
			return backupstore.Capacity{Bytes: 0, BytesKnown: false, Inodes: 1_000_000, InodesKnown: true}, nil
		}
		return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	historyCommand(t, app, "finished", "v2", 0, nil)
	job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	err = app.runBackupJob(job2)
	if !errors.Is(err, backupstore.ErrCapacity) {
		t.Fatalf("expected ErrCapacity when BytesKnown=false on warm claim, got %v", err)
	}
	if storeCapCalls.Load() == 0 {
		t.Fatal("expected ensureWarmClaimCapacity to query target storePath for unknown bytes")
	}
}

func TestRound3SteadyStateConfigsVolUrgentGCSymlinkAndMinFreeSeparation(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	t.Run("steady-state backup evicts warm workdir when configs volume is full", func(t *testing.T) {
		preBackupStorageCapacity = abundantWarmCapacity
		app := historyTestApp(t)
		app.runtimeConfig.WarmWorkdirMode = "always"
		app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

		app.mu.Lock()
		app.devices["DEV2"] = &device{UDID: "DEV2", Name: "Phone 2", IsOnline: true, BatteryLevel: 90, IsCharging: true, Connection: "USB"}
		app.configs["DEV2"] = &backupConfig{
			UDID: "DEV2", BackupDirectory: app.paths.BackupsRoot, History: backupstore.Policy{Enabled: true, Count: 2},
		}
		app.mu.Unlock()
		for _, udid := range []string{"CONTROL", "DEV2"} {
			target := udid
			app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
				writeHistoryBackup(t, filepath.Join(args[len(args)-1], target), "finished", "v1")
				return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
			}
			job, err := app.beginBackupJob(udid, "", "", false, backupRequest{Mode: "auto"})
			if err != nil || app.runBackupJob(job) != nil {
				t.Fatalf("seed %s failed", udid)
			}
		}
		app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
		if _, ok := app.warmController().peekReady("CONTROL"); !ok {
			t.Fatal("expected CONTROL warm workdir")
		}

		// ConfigsRoot appears full only while CONTROL warm workdir exists; backup data volume has 200 GiB free.
		configsRoot := app.paths.ConfigsRoot
		preBackupStorageCapacity = func(path string) (backupstore.Capacity, error) {
			if path == configsRoot {
				if _, hasWarm := app.warmController().peekReady("CONTROL"); hasWarm {
					return backupstore.Capacity{Bytes: 1 << 20, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
				}
			}
			return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		}
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			writeHistoryBackup(t, filepath.Join(args[len(args)-1], "DEV2"), "finished", "v2")
			return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
		}
		job, err := app.beginBackupJob("DEV2", "", "", false, backupRequest{Mode: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.runBackupJob(job); err != nil {
			t.Fatalf("steady-state DEV2 backup should evict CONTROL warm on full ConfigsRoot and succeed: %v", err)
		}
		if _, stillHasWarm := app.warmController().peekReady("CONTROL"); stillHasWarm {
			t.Fatal("CONTROL warm workdir should have been evicted to protect ConfigsRoot")
		}
	})

	t.Run("IOSBK_MIN_FREE_BYTES does not block retention shrink or restore when tx headroom is sufficient", func(t *testing.T) {
		preBackupStorageCapacity = abundantWarmCapacity
		app := historyTestApp(t)
		app.runtimeConfig.WarmWorkdirMode = "off"
		app.runtimeConfig.MinFreeBytes = 20 << 30 // 20 GiB GC-defer/warm floor

		app.mu.Lock()
		app.configs["CONTROL"].History = backupstore.Policy{Enabled: true, Count: 3}
		app.mu.Unlock()
		for i := 1; i <= 3; i++ {
			historyCommand(t, app, "finished", fmt.Sprintf("v%d", i), 0, nil)
			job, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
			if err != nil || app.runBackupJob(job) != nil {
				t.Fatalf("seed %d failed", i)
			}
		}

		// Only 15 GiB free (< 20 GiB IOSBK_MIN_FREE_BYTES, >> 16 MiB tx floor): shrinking count 3->1 MUST succeed!
		preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
			return backupstore.Capacity{Bytes: 15 << 30, BytesKnown: true, Inodes: 500_000, InodesKnown: true}, nil
		}
		app.mu.Lock()
		app.configs["CONTROL"].History = backupstore.Policy{Enabled: true, Count: 1}
		app.configs["CONTROL"].HistoryPolicyPending = true
		app.mu.Unlock()
		job := &backupJob{
			id:                "bkp-shrink-1",
			udid:              "CONTROL",
			ctx:               context.Background(),
			config:            cloneBackupConfig(app.configs["CONTROL"]),
			historyPolicyOnly: true,
		}
		if _, err := app.prepareBackupHistory(job, app.paths.BackupsRoot); err != nil {
			t.Fatalf("retention shrink with 15 GiB free must succeed despite 20 GiB IOSBK_MIN_FREE_BYTES: %v", err)
		}
		if pts := historyPoints(t, app); len(pts) != 1 {
			t.Fatalf("expected 1 point remaining after shrink GC, got %d", len(pts))
		}
		// Restore with 5 GiB on ConfigsRoot and 200 GiB on BackupsRoot must also succeed.
		configsRoot := app.paths.ConfigsRoot
		preBackupStorageCapacity = func(p string) (backupstore.Capacity, error) {
			if p == configsRoot {
				return backupstore.Capacity{Bytes: 5 << 30, BytesKnown: true, Inodes: 500_000, InodesKnown: true}, nil
			}
			return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 500_000, InodesKnown: true}, nil
		}
		dir, cleanup, err := app.prepareHistoryRestore(context.Background(), "CONTROL", app.paths.BackupsRoot)
		if err != nil {
			t.Fatalf("prepareHistoryRestore with 5 GiB configs vol must succeed: %v", err)
		}
		cleanup()
		if dir == "" {
			t.Fatal("expected restore directory")
		}
	})

	t.Run("retargeted backup root symlink switches to new store", func(t *testing.T) {
		preBackupStorageCapacity = abundantWarmCapacity
		app := historyTestApp(t)
		app.runtimeConfig.WarmWorkdirMode = "off"

		baseDir := app.paths.BackupsRoot
		oldTarget := filepath.Join(baseDir, "vol-old")
		newTarget := filepath.Join(baseDir, "vol-new")
		if err := os.MkdirAll(oldTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(newTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		linkRoot := filepath.Join(baseDir, "active-link")
		if err := os.Symlink(oldTarget, linkRoot); err != nil {
			t.Fatal(err)
		}
		app.mu.Lock()
		app.configs["CONTROL"].BackupDirectory = linkRoot
		app.mu.Unlock()

		historyCommand(t, app, "finished", "v1", 0, nil)
		job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil || app.runBackupJob(job1) != nil {
			t.Fatal("first backup on old symlink target failed")
		}
		st1, err := app.backupStorage.deviceState("CONTROL")
		if err != nil {
			t.Fatal(err)
		}

		// Retarget symlink from oldTarget -> newTarget.
		if err := os.Remove(linkRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(newTarget, linkRoot); err != nil {
			t.Fatal(err)
		}
		historyCommand(t, app, "finished", "v2", 0, nil)
		job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil || app.runBackupJob(job2) != nil {
			t.Fatal("second backup on retargeted symlink failed")
		}
		st2, err := app.backupStorage.deviceState("CONTROL")
		if err != nil {
			t.Fatal(err)
		}
		if st2.StoreID == st1.StoreID {
			t.Fatalf("retargeted symlink reused old StoreID %s instead of switching to new target", st1.StoreID)
		}
	})

	t.Run("acquireHistoryMutation release wakes pending warmup", func(t *testing.T) {
		preBackupStorageCapacity = abundantWarmCapacity
		app := historyTestApp(t)
		app.runtimeConfig.WarmWorkdirMode = "always"
		app.warmCloneProbe = func(context.Context, *backupstore.Store) (bool, error) { return false, nil }

		w := app.warmController()
		// Drain any prior wake signal.
		select {
		case <-w.wakeCh:
		default:
		}
		release, err := app.acquireHistoryMutation("DEV-OTHER")
		if err != nil {
			t.Fatal(err)
		}
		app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
		release()
		select {
		case <-w.wakeCh:
		default:
			t.Fatal("expected acquireHistoryMutation release to wake pending warmup queue")
		}
	})

	t.Run("disable history ignores already-frozen low-space old store", func(t *testing.T) {
		preBackupStorageCapacity = abundantWarmCapacity
		app := historyTestApp(t)
		app.runtimeConfig.WarmWorkdirMode = "off"

		volA := filepath.Join(app.paths.BackupsRoot, "vol-a")
		volB := filepath.Join(app.paths.BackupsRoot, "vol-b")
		if err := os.MkdirAll(volA, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(volB, 0o700); err != nil {
			t.Fatal(err)
		}
		app.mu.Lock()
		app.configs["CONTROL"].BackupDirectory = volA
		app.mu.Unlock()

		// 1. Seed backup on volA, then disable history (freezing volA points as Manual).
		historyCommand(t, app, "finished", "v1", 0, nil)
		job1, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil || app.runBackupJob(job1) != nil {
			t.Fatal("seed on volA failed")
		}
		stA, err := app.backupStorage.deviceState("CONTROL")
		if err != nil {
			t.Fatal(err)
		}
		volAStorePath, _ := app.backupStorage.storePath(stA.StoreID)
		app.mu.Lock()
		app.configs["CONTROL"].History = backupstore.Policy{Enabled: false}
		app.mu.Unlock()
		disJob1 := &backupJob{id: "bkp-dis-a", udid: "CONTROL", ctx: context.Background(), config: cloneBackupConfig(app.configs["CONTROL"]), historyPolicyOnly: true}
		if _, err := app.prepareBackupHistory(disJob1, volA); err != nil {
			t.Fatalf("disable on volA failed: %v", err)
		}

		// 2. Switch to volB and re-enable history.
		app.mu.Lock()
		app.configs["CONTROL"].BackupDirectory = volB
		app.configs["CONTROL"].History = backupstore.Policy{Enabled: true, Count: 2}
		app.mu.Unlock()
		historyCommand(t, app, "finished", "v2", 0, nil)
		job2, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
		if err != nil || app.runBackupJob(job2) != nil {
			t.Fatal("backup on volB failed")
		}

		// 3. Now volA only has 1 MiB free, while volB & ConfigsRoot have 200 GiB free.
		// Disabling history on volB must succeed because volA is already frozen (all Manual).
		preBackupStorageCapacity = func(p string) (backupstore.Capacity, error) {
			if p == volAStorePath {
				return backupstore.Capacity{Bytes: 1 << 20, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
			}
			return backupstore.Capacity{Bytes: 200 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		}
		app.mu.Lock()
		app.configs["CONTROL"].History = backupstore.Policy{Enabled: false}
		app.mu.Unlock()
		disJob2 := &backupJob{id: "bkp-dis-b", udid: "CONTROL", ctx: context.Background(), config: cloneBackupConfig(app.configs["CONTROL"]), historyPolicyOnly: true}
		if _, err := app.prepareBackupHistory(disJob2, volB); err != nil {
			t.Fatalf("disable on volB must not be blocked by already-frozen low-space volA: %v", err)
		}
	})
}

func TestWarmWorkdirSkipsOnReadOnlyStoreWithoutMarkingUncertain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC directory write restrictions")
	}
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()
	preBackupStorageCapacity = abundantWarmCapacity

	app := historyTestApp(t)
	app.runtimeConfig.WarmWorkdirMode = "auto"

	historyCommand(t, app, "finished", "v1", 0, nil)
	job, err := app.beginBackupJob("CONTROL", "", "", false, backupRequest{Mode: "auto"})
	if err != nil || app.runBackupJob(job) != nil {
		t.Fatalf("initial backup failed: %v", err)
	}

	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	storePath, ok := app.backupStorage.storePath(st.StoreID)
	if !ok {
		t.Fatal("missing storePath")
	}
	store, err := app.backupStorage.store(st.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(storePath, "work")
	if err := os.Chmod(workDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(workDir, 0o700) })

	// 真实 ProbeClone 遇到 EACCES 时仅跳过预热，绝不把健康历史库标死为 ErrUncertain。
	app.prepareWarmWorkForDevice(context.Background(), "CONTROL")
	if _, ready := app.warmController().peekReady("CONTROL"); ready {
		t.Fatal("warm workdir must not be marked ready on read-only work dir")
	}
	if _, err := store.ReadSnapshot(); err != nil {
		t.Fatalf("store became unreadable/uncertain after warm ProbeClone EACCES: %v", err)
	}
}
