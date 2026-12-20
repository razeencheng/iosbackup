package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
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

	// Register matching warmRun holding that single lease -> in_use must be false so UI buttons stay usable.
	fakeRun := &warmRun{cancel: func() {}, done: make(chan struct{})}
	w.mu.Lock()
	w.running["CONTROL"] = fakeRun
	w.mu.Unlock()
	w.setRunningBaseline("CONTROL", fakeRun, latest.StoreID, latest.ID)
	defer func() {
		w.mu.Lock()
		delete(w.running, "CONTROL")
		w.mu.Unlock()
	}()
	used, err = app.historyPointInUse(store, latest)
	if err != nil || used {
		t.Fatalf("expected in_use=false when single lease belongs to preemptible warmup, got used=%v err=%v", used, err)
	}

	// Second real lease concurrently held -> in_use must return true again.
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
