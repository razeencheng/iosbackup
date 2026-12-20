package app

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
)

func TestCollectBackupHistoryIfUrgentDefersWhenHeadroomAbundant(t *testing.T) {
	oldCap := preBackupStorageCapacity
	defer func() { preBackupStorageCapacity = oldCap }()

	app := newApplication()
	udid := "TEST-GC-DEFER-01"
	root := t.TempDir()
	app.paths.BackupsRoot = root
	app.paths.ConfigsRoot = t.TempDir()
	app.backupStorage = newBackupStorage(filepath.Join(app.paths.ConfigsRoot, "history-stores.json"), app.plistLimit())
	storeID, err := app.backupStorage.create(context.Background(), root, udid)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	store, err := app.backupStorage.store(storeID)
	if err != nil {
		t.Fatalf("store: %v", err)
	}

	epochID, err := backupstore.NewID()
	if err != nil {
		t.Fatal(err)
	}
	gen := backupstore.Generation{ID: epochID, Kind: "unencrypted", CreatedAt: time.Now().UTC()}

	var latest backupstore.Point
	for i := 0; i < 3; i++ {
		work, err := store.NewWork("job-gc-" + string(rune('a'+i)))
		if err != nil {
			t.Fatalf("NewWork: %v", err)
		}
		if err := os.MkdirAll(work.Directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work.Directory, "Info.plist"), []byte("<plist><dict/></plist>"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work.Directory, "Status.plist"), []byte("<plist><dict><key>SnapshotState</key><string>finished</string></dict></plist>"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work.Directory, "Manifest.plist"), []byte("<plist><dict><key>IsEncrypted</key><false/></dict></plist>"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work.Directory, "Manifest.db"), []byte("SQLite format 3\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		loc, _ := time.LoadLocation("Asia/Shanghai")
		completedAt := time.Now().UTC().Add(-time.Duration(3-i) * time.Minute)
		pt := backupstore.Point{
			EpochID:     epochID,
			Generation:  gen,
			CompletedAt: completedAt,
			Day:         completedAt.In(loc).Format("2006-01-02"),
			Timezone:    "Asia/Shanghai",
			State:       "normal",
			Check:       backupstore.Check{Scope: "quick", State: "passed", CheckedAt: time.Now().UTC()},
		}
		if err := store.StageSealing(work.ID, pt); err != nil {
			t.Fatalf("StageSealing: %v", err)
		}
		saved, err := store.Commit(context.Background(), work.ID, pt)
		if err != nil {
			t.Fatalf("Commit: %v", err)
		}
		latest = saved
	}

	st := historyDeviceState{
		EpochID:     epochID,
		StoreID:     storeID,
		Root:        root,
		Phase:       "active",
		Count:       2,
		LatestStore: storeID,
		LatestPoint: latest.ID,
	}

	// Abundant headroom: 500 GiB free, abundant inodes -> must defer pre-backup GC (still 3 points).
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 500 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	deferred, err := app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, latest, false)
	if err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent abundant: %v", err)
	}
	if !deferred {
		t.Fatal("expected deferred=true with abundant headroom")
	}
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 3 {
		t.Fatalf("expected GC to be deferred with 500 GiB free, got %d points", len(snap.Points))
	}

	// Warm hit already has copy on disk: 25 GiB free (>= 20 GiB floor, < 2*largeBaseline) -> must defer GC.
	largeBaseline := latest
	largeBaseline.Bytes = 40 << 30
	largeBaseline.BytesKnown = true
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 25 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	deferred, err = app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, largeBaseline, true)
	if err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent warmReady: %v", err)
	}
	if !deferred {
		t.Fatal("expected deferred=true when warmReady=true and 25 GiB free")
	}
	snap, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 3 {
		t.Fatalf("expected GC to be deferred when warmReady=true and 25 GiB free, got %d points", len(snap.Points))
	}

	// Low free inodes (500 GiB free bytes, only 1000 inodes) -> MUST trigger urgent sync GC to prevent inode exhaustion loop.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 500 << 30, BytesKnown: true, Inodes: 1000, InodesKnown: true}, nil
	}
	deferred, err = app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, latest, false)
	if err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent low inodes: %v", err)
	}
	if deferred {
		t.Fatal("expected deferred=false when free inodes are low")
	}
	snap, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 2 {
		t.Fatalf("expected urgent sync GC when free inodes are low, got %d points", len(snap.Points))
	}

	// Verify additive MinFreeBytes floor: MinFreeBytes=100GiB + 40GiB baseline requires 140GiB; 110GiB must NOT defer.
	st.Count = 1
	app.runtimeConfig.MinFreeBytes = 100 << 30
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 110 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	deferred, err = app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, largeBaseline, false)
	if err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent MinFreeBytes additive: %v", err)
	}
	if deferred {
		t.Fatal("expected deferred=false when 110 GiB < 40 GiB + 100 GiB MinFreeBytes")
	}
	snap, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 1 {
		t.Fatalf("expected urgent sync GC when 110 GiB < 40 GiB + 100 GiB MinFreeBytes, got %d points", len(snap.Points))
	}
}

func TestPrepareBackupHistoryRetriesWithSyncGCAfterDeferredCapacityFailure(t *testing.T) {
	oldCap := preBackupStorageCapacity
	oldPrep := prepareBackupHistoryFrom
	defer func() {
		preBackupStorageCapacity = oldCap
		prepareBackupHistoryFrom = oldPrep
	}()

	app := newApplication()
	udid := "TEST-GC-RETRY-01"
	root := t.TempDir()
	app.paths.BackupsRoot = root
	app.paths.ConfigsRoot = t.TempDir()
	app.backupStorage = newBackupStorage(filepath.Join(app.paths.ConfigsRoot, "history-stores.json"), app.plistLimit())
	storeID, err := app.backupStorage.create(context.Background(), root, udid)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	store, err := app.backupStorage.store(storeID)
	if err != nil {
		t.Fatalf("store: %v", err)
	}

	epochID, err := backupstore.NewID()
	if err != nil {
		t.Fatal(err)
	}
	gen := backupstore.Generation{ID: epochID, Kind: "unencrypted", CreatedAt: time.Now().UTC()}
	if err := app.generationRegistry().save(backupGenerations{
		Schema:      1,
		UDID:        udid,
		Current:     gen.ID,
		Generations: map[string]backupstore.Generation{gen.ID: gen},
	}); err != nil {
		t.Fatalf("save generation state: %v", err)
	}

	var latest backupstore.Point
	for i := 0; i < 3; i++ {
		work, err := store.NewWork("job-retry-" + string(rune('a'+i)))
		if err != nil {
			t.Fatalf("NewWork: %v", err)
		}
		if err := os.MkdirAll(work.Directory, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"Info.plist":     "<plist><dict/></plist>",
			"Status.plist":   "<plist><dict><key>SnapshotState</key><string>finished</string></dict></plist>",
			"Manifest.plist": "<plist><dict><key>IsEncrypted</key><false/></dict></plist>",
			"Manifest.db":    "SQLite format 3\x00",
		} {
			if err := os.WriteFile(filepath.Join(work.Directory, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		loc, _ := time.LoadLocation("Asia/Shanghai")
		completedAt := time.Now().UTC().Add(-time.Duration(3-i) * time.Minute)
		pt := backupstore.Point{
			EpochID:     epochID,
			Generation:  gen,
			CompletedAt: completedAt,
			Day:         completedAt.In(loc).Format("2006-01-02"),
			Timezone:    "Asia/Shanghai",
			State:       "normal",
			Check:       backupstore.Check{Scope: "quick", State: "passed", CheckedAt: time.Now().UTC()},
		}
		if err := store.StageSealing(work.ID, pt); err != nil {
			t.Fatalf("StageSealing: %v", err)
		}
		saved, err := store.Commit(context.Background(), work.ID, pt)
		if err != nil {
			t.Fatalf("Commit: %v", err)
		}
		latest = saved
	}

	st := historyDeviceState{
		EpochID:       epochID,
		StoreID:       storeID,
		Root:          root,
		Phase:         "active",
		Count:         2,
		LatestStore:   storeID,
		LatestPoint:   latest.ID,
		MigrationDone: true,
	}
	if err := app.backupStorage.saveDevice(udid, st); err != nil {
		t.Fatalf("saveDevice: %v", err)
	}
	app.mu.Lock()
	app.configs[udid] = &backupConfig{
		History: backupstore.Policy{Enabled: true, Count: 2},
	}
	app.mu.Unlock()

	// Pretend volume has >262144 free inodes & abundant bytes so pre-backup GC defers.
	preBackupStorageCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{Bytes: 500 << 30, BytesKnown: true, Inodes: 300_000, InodesKnown: true}, nil
	}
	// Simulate ENOSPC (e.g. baseline had 350k files > 300k free inodes) on first prepareFrom attempt.
	attempts := 0
	prepareBackupHistoryFrom = func(m *backupStorage, ctx context.Context, id, jobID, sourceID, baseline string, options backupstore.CopyOptions) (backupstore.Work, backupstore.CopyReport, error) {
		attempts++
		if attempts == 1 {
			snap, err := store.Snapshot()
			if err != nil {
				return backupstore.Work{}, backupstore.CopyReport{}, err
			}
			if len(snap.Points) != 3 {
				t.Errorf("expected 3 points before capacity retry GC, got %d", len(snap.Points))
			}
			return backupstore.Work{}, backupstore.CopyReport{}, syscall.ENOSPC
		}
		return m.prepareFrom(ctx, id, jobID, sourceID, baseline, options)
	}

	job := &backupJob{
		id:      "bkp-retry-01",
		udid:    udid,
		ctx:     context.Background(),
		config:  cloneBackupConfig(app.configs[udid]),
		request: backupRequest{Mode: "auto"},
	}
	run, err := app.prepareBackupHistory(job, root)
	if err != nil {
		t.Fatalf("prepareBackupHistory expected recovery after sync GC retry, got error: %v", err)
	}
	defer func() {
		if run != nil && run.store != nil && run.work.ID != "" {
			_ = run.store.AbortWork(context.Background(), run.work.ID)
		}
	}()
	if attempts != 2 {
		t.Fatalf("prepareBackupHistoryFrom attempts = %d, want 2", attempts)
	}
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 2 {
		t.Fatalf("expected synchronous GC to reclaim oldest point on retry, got %d points", len(snap.Points))
	}
}
