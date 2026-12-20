package app

import (
	"context"
	"os"
	"path/filepath"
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
	if err := app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, latest, false); err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent abundant: %v", err)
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
	if err := app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, largeBaseline, true); err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent warmReady: %v", err)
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
	if err := app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, latest, false); err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent low inodes: %v", err)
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
	if err := app.collectBackupHistoryIfUrgent(context.Background(), udid, st, gen, largeBaseline, false); err != nil {
		t.Fatalf("collectBackupHistoryIfUrgent MinFreeBytes additive: %v", err)
	}
	snap, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 1 {
		t.Fatalf("expected urgent sync GC when 110 GiB < 40 GiB + 100 GiB MinFreeBytes, got %d points", len(snap.Points))
	}
}
