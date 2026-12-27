package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestBackupConfigStoreConcurrentUpdates(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "backup_configs.json")
	store := newBackupConfigStore(path, []string{root})

	const count = 100
	var wg sync.WaitGroup
	errCh := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cfg := validBackupConfig(root)
			cfg.UDID = fmt.Sprintf("DEVICE-%03d", i)
			errCh <- store.Put(cfg)
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	configs, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != count {
		t.Fatalf("并发更新后应保留 %d 条配置，得到 %d", count, len(configs))
	}

	var envelope backupConfigEnvelope
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("磁盘文件必须始终是有效 JSON: %v", err)
	}
	if envelope.SchemaVersion != backupConfigSchemaVersion || len(envelope.Configs) != count {
		t.Fatalf("无效 envelope: %+v", envelope)
	}
}

func TestBackupConfigStoreMigratesLegacyMap(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "backup_configs.json")
	cfg := validBackupConfig(root)
	legacy, _ := json.Marshal(map[string]backupConfig{cfg.UDID: cfg})
	if err := os.WriteFile(path, legacy, 0644); err != nil {
		t.Fatal(err)
	}

	store := newBackupConfigStore(path, []string{root})
	configs, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("应迁移一条旧配置，得到 %d", len(configs))
	}
	var envelope backupConfigEnvelope
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.SchemaVersion != backupConfigSchemaVersion {
		t.Fatalf("旧格式应立即迁移成 schema envelope: %v, %+v", err, envelope)
	}
}

func TestBackupConfigStoreLoadsConfigWithoutRemovedAtAsActive(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "backup_configs.json")
	cfg := validBackupConfig(root)
	data, err := json.Marshal(backupConfigEnvelope{
		SchemaVersion: backupConfigSchemaVersion,
		Configs:       map[string]backupConfig{cfg.UDID: cfg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	store := newBackupConfigStore(path, []string{root})
	configs, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if configs[cfg.UDID].RemovedAt != nil {
		t.Fatal("不含 removed_at 的旧配置必须保持活动状态")
	}
}

func TestBackupConfigStoreRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup_configs.json")
	data := []byte(`{"schema_version":999,"configs":{}}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	store := newBackupConfigStore(path, []string{t.TempDir()})
	if _, err := store.Load(); err == nil {
		t.Fatal("必须拒绝未知的更高 schema_version")
	}
}

func TestBackupConfigStoreFallsBackToLastGood(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "backup_configs.json")
	store := newBackupConfigStore(path, []string{root})
	cfg := validBackupConfig(root)
	if err := store.Put(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"broken"`), 0600); err != nil {
		t.Fatal(err)
	}

	reloaded := newBackupConfigStore(path, []string{root})
	configs, err := reloaded.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := configs[cfg.UDID]; !ok {
		t.Fatal("主文件损坏时应读取 last-good 配置")
	}
	data, _ := os.ReadFile(path)
	if string(data) != `{"broken"` {
		t.Fatal("回退读取不得覆盖损坏主文件，便于诊断")
	}
}

func TestBackupConfigStoreDistinguishesEmptyVolumeFromCorruptOrLastGoodOnly(t *testing.T) {
	t.Run("both primary and last-good missing is legal fresh empty volume", func(t *testing.T) {
		dir := t.TempDir()
		store := newBackupConfigStore(filepath.Join(dir, "backup_configs.json"), []string{dir})
		configs, err := store.Load()
		if err != nil {
			t.Fatalf("fresh empty volume Load() failed: %v", err)
		}
		if len(configs) != 0 {
			t.Fatalf("fresh empty volume returned %d configs, want 0", len(configs))
		}
	})

	t.Run("primary missing while last-good exists fails closed without wrapping ErrNotExist", func(t *testing.T) {
		root := t.TempDir()
		dir := t.TempDir()
		path := filepath.Join(dir, "backup_configs.json")
		store := newBackupConfigStore(path, []string{root})
		cfg := validBackupConfig(root)
		if err := store.Put(cfg); err != nil {
			t.Fatal(err)
		}
		lastGoodBefore, err := os.ReadFile(path + ".last-good")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}

		reloaded := newBackupConfigStore(path, []string{root})
		_, err = reloaded.Load()
		if err == nil {
			t.Fatal("missing primary with existing last-good must fail closed")
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing primary with existing last-good must NOT wrap os.ErrNotExist: %v", err)
		}
		if !errors.Is(err, errBackupConfigCorrupt) {
			t.Fatalf("expected errBackupConfigCorrupt, got: %v", err)
		}
		lastGoodAfter, err := os.ReadFile(path + ".last-good")
		if err != nil || string(lastGoodAfter) != string(lastGoodBefore) {
			t.Fatal("last-good file must remain completely untouched")
		}
	})

	t.Run("corrupt primary with missing last-good must NOT wrap os.ErrNotExist", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "backup_configs.json")
		if err := os.WriteFile(path, []byte(`{"broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := newBackupConfigStore(path, []string{dir})
		_, err := store.Load()
		if err == nil {
			t.Fatal("corrupt primary with missing last-good must fail closed")
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt primary with missing last-good must NOT satisfy errors.Is(err, os.ErrNotExist): %v", err)
		}
		if !errors.Is(err, errBackupConfigCorrupt) {
			t.Fatalf("expected errBackupConfigCorrupt, got: %v", err)
		}
	})

	t.Run("corrupt primary and corrupt last-good fails closed without wrapping ErrNotExist", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "backup_configs.json")
		if err := os.WriteFile(path, []byte(`{"broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".last-good", []byte(`{"also-broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := newBackupConfigStore(path, []string{dir})
		_, err := store.Load()
		if err == nil || errors.Is(err, os.ErrNotExist) || !errors.Is(err, errBackupConfigCorrupt) {
			t.Fatalf("unexpected error for double-corrupt config: %v", err)
		}
	})

	t.Run("unreadable primary fails closed without wrapping ErrNotExist", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses DAC read restrictions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "backup_configs.json")
		if err := os.WriteFile(path, []byte(`{"schema_version":1,"configs":{}}`), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		store := newBackupConfigStore(path, []string{dir})
		_, err := store.Load()
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unreadable primary got err=%v, want non-ENOENT error", err)
		}
	})
}

func TestBackupConfigStoreLoadAllowsNonTraversableBackupRootButStillRejectsEscapes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC traverse restrictions")
	}

	t.Run("non-traversable BackupsRoot still loads persisted configs for per-device degradation", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgDir := t.TempDir()
		path := filepath.Join(cfgDir, "backup_configs.json")
		store := newBackupConfigStore(path, []string{root})
		cfg := validBackupConfig(root)
		if err := store.Put(cfg); err != nil {
			t.Fatal(err)
		}

		// 模拟非 Root 挂载了 0700 异主（此处用 0000 模拟不可遍历）的 /backups 目录。
		if err := os.Chmod(root, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(root, 0o700) })

		reloaded := newBackupConfigStore(path, []string{root})
		loaded, err := reloaded.Load()
		if err != nil {
			t.Fatalf("Load() must not classify non-traversable BackupsRoot as corrupt config: %v", err)
		}
		if _, ok := loaded[cfg.UDID]; !ok {
			t.Fatalf("loaded configs missing %s: %+v", cfg.UDID, loaded)
		}

		// 写入路径 Put 仍保持严格校验，不放宽无法遍历目录的新增/修改。
		if err := reloaded.Put(cfg); err == nil {
			t.Fatal("Put() must remain strict when BackupsRoot is non-traversable")
		}
	})

	t.Run("single non-traversable device subdir does not block loading sibling configs", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "backups")
		alice := filepath.Join(root, "alice")
		bob := filepath.Join(root, "bob")
		if err := os.MkdirAll(alice, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(bob, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgDir := t.TempDir()
		path := filepath.Join(cfgDir, "backup_configs.json")
		store := newBackupConfigStore(path, []string{root})
		cfgAlice := validBackupConfig(root)
		cfgAlice.UDID = "ALICE-001"
		cfgAlice.BackupDirectory = filepath.Join(alice, "sub")
		cfgBob := validBackupConfig(root)
		cfgBob.UDID = "BOB-001"
		cfgBob.BackupDirectory = bob
		if err := store.Replace(map[string]backupConfig{
			cfgAlice.UDID: cfgAlice,
			cfgBob.UDID:   cfgBob,
		}); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(alice, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(alice, 0o700) })

		reloaded := newBackupConfigStore(path, []string{root})
		loaded, err := reloaded.Load()
		if err != nil {
			t.Fatalf("Load() failed when single device subdir is non-traversable: %v", err)
		}
		if len(loaded) != 2 {
			t.Fatalf("loaded %d configs, want 2", len(loaded))
		}

		// 更新健康设备 BOB 的备份时间戳并调用 Replace，不应因未改动的降级设备 ALICE 而失败。
		bobUpdated := loaded[cfgBob.UDID]
		wantTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		bobUpdated.LastBackup = wantTime
		loaded[cfgBob.UDID] = bobUpdated
		if err := reloaded.Replace(loaded); err != nil {
			t.Fatalf("Replace() failed when updating healthy sibling while degraded device directory is unchanged: %v", err)
		}
		persisted, err := newBackupConfigStore(path, []string{root}).Load()
		if err != nil || !persisted[cfgBob.UDID].LastBackup.Equal(wantTime) {
			t.Fatalf("persisted BOB LastBackup = %v err=%v, want %v", persisted[cfgBob.UDID].LastBackup, err, wantTime)
		}

		// 但若修改降级设备的 BackupDirectory 或新增指向不可遍历目录的设备，Replace 仍必须严格拒绝。
		changedAlice := cloneBackupConfigs(loaded)
		a := changedAlice[cfgAlice.UDID]
		a.BackupDirectory = filepath.Join(alice, "changed")
		changedAlice[cfgAlice.UDID] = a
		if err := reloaded.Replace(changedAlice); err == nil {
			t.Fatal("Replace() must still reject changing BackupDirectory to a non-traversable path")
		}
		addedCharlie := cloneBackupConfigs(loaded)
		charlie := validBackupConfig(root)
		charlie.UDID = "CHARLIE-001"
		charlie.BackupDirectory = filepath.Join(alice, "new-device")
		addedCharlie[charlie.UDID] = charlie
		if err := reloaded.Replace(addedCharlie); err == nil {
			t.Fatal("Replace() must still reject adding a new device pointing into a non-traversable path")
		}
	})

	t.Run("symlink pointing into non-traversable outside dir is still rejected on Load", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "backups")
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "secret"), 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "escape")
		if err := os.Symlink(filepath.Join(outside, "secret"), link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if err := os.Chmod(outside, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })

		cfgDir := t.TempDir()
		path := filepath.Join(cfgDir, "backup_configs.json")
		cfg := validBackupConfig(root)
		cfg.BackupDirectory = filepath.Join(link, "device")
		raw, err := json.Marshal(backupConfigEnvelope{
			SchemaVersion: backupConfigSchemaVersion,
			Configs:       map[string]backupConfig{cfg.UDID: cfg},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		store := newBackupConfigStore(path, []string{root})
		if _, err := store.Load(); err == nil {
			t.Fatal("Load() must still reject symlink pointing into non-traversable outside directory")
		}
	})

	t.Run("deferred permission-fallback dir is strictly re-validated before backup write or index read", func(t *testing.T) {
		base := t.TempDir()
		configsDir := filepath.Join(base, "configs")
		backupsDir := filepath.Join(base, "backups")
		outsideDir := filepath.Join(base, "outside")
		sealedAncestor := filepath.Join(backupsDir, "sealed")
		if err := os.MkdirAll(configsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sealedAncestor, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outsideDir, 0o700); err != nil {
			t.Fatal(err)
		}
		escapeLink := filepath.Join(sealedAncestor, "escape")
		if err := os.Symlink(outsideDir, escapeLink); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		// 启动前先封禁祖先目录权限，使 Load 走降级校验。
		if err := os.Chmod(sealedAncestor, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sealedAncestor, 0o700) })

		cfg := validBackupConfig(backupsDir)
		cfg.UDID = "DEFERRED-001"
		cfg.BackupDirectory = filepath.Join(escapeLink, "device-out")
		raw, err := json.Marshal(backupConfigEnvelope{
			SchemaVersion: backupConfigSchemaVersion,
			Configs:       map[string]backupConfig{cfg.UDID: cfg},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(configsDir, "backup_configs.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		rt := defaultRuntimeConfig()
		rt.ConfigsRoot = configsDir
		rt.BackupsRoot = backupsDir
		app := newApplicationWithRuntime(context.Background(), rt)
		if err := app.loadConfigs(); err != nil {
			t.Fatalf("loadConfigs with non-traversable ancestor must succeed in degraded mode: %v", err)
		}
		app.mu.RLock()
		loadedCfg := *app.configs[cfg.UDID]
		app.mu.RUnlock()
		if !loadedCfg.backupDirValidationDeferred {
			t.Fatal("expected backupDirValidationDeferred=true for permission-fallback loaded config")
		}

		// 挂载权限恢复后，首次实际校验/索引/备份前必须发现符号链接逃逸并拒绝，绝不向 outsideDir 创建目录。
		if err := os.Chmod(sealedAncestor, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := app.ensureBackupDirectoryVerified(cfg.UDID, loadedCfg); err == nil {
			t.Fatal("ensureBackupDirectoryVerified must reject symlink escape after permissions recover")
		}
		if _, err := app.resolveBackupIndexSource(context.Background(), cfg.UDID); err == nil {
			t.Fatal("resolveBackupIndexSource must reject symlink escape after permissions recover")
		}
		if _, err := os.Lstat(filepath.Join(outsideDir, "device-out")); !os.IsNotExist(err) {
			t.Fatalf("escape target inside outsideDir must never be created: %v", err)
		}
	})
}
