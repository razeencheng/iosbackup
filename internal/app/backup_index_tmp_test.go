package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"iosbackup/internal/backupstore"
)

func TestRemoteBridgeDefaultSocketPathUsesTempDir(t *testing.T) {
	app := newApplication()
	want := filepath.Join(os.TempDir(), fmt.Sprintf("iosbk-remote-%d", os.Geteuid()), "usbmuxd-remote")
	if got := app.remoteBridgeSocketPath(); got != want {
		t.Fatalf("remoteBridgeSocketPath() = %q, want %q", got, want)
	}
	if strings.HasPrefix(app.remoteBridgeSocketPath(), dirRun+"/") {
		t.Fatalf("remoteBridgeSocketPath() must not depend on %s", dirRun)
	}
}

func TestStreamBackupManifestFileRowsPassesInitDevNullAndTmpDirEnv(t *testing.T) {
	dir := t.TempDir()
	fakeSQLite := filepath.Join(dir, "fake-sqlite3")
	envDump := filepath.Join(dir, "captured.txt")
	script := `#!/bin/sh
{
  printf 'ARGS:%s\n' "$*"
  printf 'TMPDIR=%s\n' "$TMPDIR"
  printf 'SQLITE_TMPDIR=%s\n' "$SQLITE_TMPDIR"
} > "` + envDump + `"
printf 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,HomeDomain,Library/test.plist,1\n'
`
	if err := os.WriteFile(fakeSQLite, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "Manifest.db")
	if err := os.WriteFile(manifest, []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}

	customTmp := filepath.Join(dir, "custom-tmp")
	if err := os.MkdirAll(customTmp, 0o700); err != nil {
		t.Fatal(err)
	}

	inheritedTmp := filepath.Join(dir, "inherited-sqlite-tmp")
	if err := os.MkdirAll(inheritedTmp, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. 显式传入 tmpDir 时，即便进程已设 SQLITE_TMPDIR，TMPDIR/SQLITE_TMPDIR 与 -init /dev/null 也必须覆盖生效。
	t.Setenv("SQLITE_TMPDIR", inheritedTmp)
	f, err := os.Open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	err = streamBackupManifestFileRows(context.Background(), fakeSQLite, f, customTmp, func(row backupManifestRow) error {
		rows++
		return nil
	})
	_ = f.Close()
	if err != nil || rows != 1 {
		t.Fatalf("streamBackupManifestFileRows(customTmp) rows=%d err=%v", rows, err)
	}
	captured, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	text := string(captured)
	for _, want := range []string{
		"-init /dev/null -readonly -batch -noheader -csv file:/dev/fd/3?mode=ro&immutable=1",
		"TMPDIR=" + customTmp + "\n",
		"SQLITE_TMPDIR=" + customTmp + "\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("captured sqlite3 invocation missing %q:\n%s", want, text)
		}
	}

	// 2. tmpDir 为空且进程已配置 SQLITE_TMPDIR 时，必须保留既有 SQLITE_TMPDIR。
	f2, err := os.Open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	err = streamBackupManifestFileRows(context.Background(), fakeSQLite, f2, "", func(row backupManifestRow) error {
		return nil
	})
	_ = f2.Close()
	if err != nil {
		t.Fatalf("streamBackupManifestFileRows(inherited) err=%v", err)
	}
	captured, err = os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(captured), "SQLITE_TMPDIR="+inheritedTmp+"\n") {
		t.Fatalf("empty tmpDir must preserve inherited SQLITE_TMPDIR (%q):\n%s", inheritedTmp, string(captured))
	}

	// 3. tmpDir 为空且 SQLITE_TMPDIR 未配置时必须回退 os.TempDir()。
	t.Setenv("SQLITE_TMPDIR", "")
	f3, err := os.Open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	err = streamBackupManifestFileRows(context.Background(), fakeSQLite, f3, "", func(row backupManifestRow) error {
		return nil
	})
	_ = f3.Close()
	if err != nil {
		t.Fatalf("streamBackupManifestFileRows(default) err=%v", err)
	}
	captured, err = os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(captured), "SQLITE_TMPDIR="+os.TempDir()+"\n") {
		t.Fatalf("empty tmpDir without SQLITE_TMPDIR did not fall back to os.TempDir() (%q):\n%s", os.TempDir(), string(captured))
	}
}

func TestBackupIndexSQLiteTmpDirCleanupAndHeadroomProtection(t *testing.T) {
	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = filepath.Join(t.TempDir(), "configs")
	cfg.BackupsRoot = filepath.Join(t.TempDir(), "backups")
	app := newApplicationWithRuntime(context.Background(), cfg)

	tmpRoot := filepath.Join(cfg.ConfigsRoot, "backup-index", ".tmp")
	staleSub := filepath.Join(tmpRoot, "sqlite-stale")
	if err := os.MkdirAll(staleSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleSub, "etilqs_1"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 非 sqlite-* 目录/文件不得被启动清理递归删除。
	unrelatedDir := filepath.Join(tmpRoot, "unrelated-user-data")
	if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unrelatedFile := filepath.Join(unrelatedDir, "Manifest.plist")
	if err := os.WriteFile(unrelatedFile, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 启动清理仅清空 sqlite-* 遗留目录，非 sqlite-* 内容保持原样。
	if err := app.cleanupBackupIndexTmpDir(); err != nil {
		t.Fatalf("cleanupBackupIndexTmpDir: %v", err)
	}
	if _, err := os.Lstat(staleSub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale sqlite-* dir was not removed: %v", err)
	}
	if data, err := os.ReadFile(unrelatedFile); err != nil || string(data) != "keep-me" {
		t.Fatalf("unrelated data under .tmp must be preserved: data=%q err=%v", string(data), err)
	}
	if err := os.RemoveAll(unrelatedDir); err != nil {
		t.Fatal(err)
	}

	// 若 BackupsRoot 被错误配置到 .tmp 子目录内（即便是 sqlite-* 命名），清理必须直接拒绝且不删备份文件。
	overlapCfg := defaultRuntimeConfig()
	overlapCfg.ConfigsRoot = filepath.Join(t.TempDir(), "configs")
	overlapCfg.BackupsRoot = filepath.Join(overlapCfg.ConfigsRoot, "backup-index", ".tmp", "sqlite-backups")
	overlapApp := newApplicationWithRuntime(context.Background(), overlapCfg)
	overlapManifest := filepath.Join(overlapCfg.BackupsRoot, "DEV-1", "Manifest.plist")
	if err := os.MkdirAll(filepath.Dir(overlapManifest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlapManifest, []byte("precious-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := overlapApp.cleanupBackupIndexTmpDir(); err == nil {
		t.Fatal("cleanupBackupIndexTmpDir must refuse when BackupsRoot overlaps .tmp")
	}
	if data, err := os.ReadFile(overlapManifest); err != nil || string(data) != "precious-backup" {
		t.Fatalf("overlapping backup data must remain untouched: data=%q err=%v", string(data), err)
	}

	// 反方向重叠：当 BackupsRoot 包含 ConfigsRoot（例如 /data 与 /data/configs），
	// 且合法设备的 backup_directory 指向 .tmp/sqlite-phone 时，启动清理也必须拒绝且不得误删。
	reverseRoot := t.TempDir()
	reverseCfg := defaultRuntimeConfig()
	reverseCfg.BackupsRoot = reverseRoot
	reverseCfg.ConfigsRoot = filepath.Join(reverseRoot, "configs")
	reverseApp := newApplicationWithRuntime(context.Background(), reverseCfg)
	reverseDevDir := filepath.Join(reverseCfg.ConfigsRoot, "backup-index", ".tmp", "sqlite-phone")
	reverseManifest := filepath.Join(reverseDevDir, "PHONE-1", "Manifest.plist")
	if err := os.MkdirAll(filepath.Dir(reverseManifest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reverseManifest, []byte("reverse-precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	reverseApp.mu.Lock()
	reverseApp.configs["PHONE-1"] = &backupConfig{UDID: "PHONE-1", BackupDirectory: reverseDevDir}
	reverseApp.mu.Unlock()
	if err := reverseApp.cleanupBackupIndexTmpDir(); err == nil {
		t.Fatal("cleanupBackupIndexTmpDir must refuse when BackupsRoot contains .tmp")
	}
	if data, err := os.ReadFile(reverseManifest); err != nil || string(data) != "reverse-precious" {
		t.Fatalf("reverse-overlapping backup data must remain untouched: data=%q err=%v", string(data), err)
	}

	// 空间低于 PR #86 预留门槛（字节或 inode）时拒绝分配暂存目录。
	app.backupIndexTmpCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{
			BytesKnown:  true,
			Bytes:       transactionMinFreeBytes, // 刚好只剩 16 MiB，不能挤占持久化事务空间
			InodesKnown: true,
			Inodes:      10000,
		}, nil
	}
	if _, _, err := app.prepareBackupIndexSQLiteTmpDir(0); !errors.Is(err, backupstore.ErrCapacity) {
		t.Fatalf("low bytes must fail with ErrCapacity, got %v", err)
	}

	app.backupIndexTmpCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{
			BytesKnown:  true,
			Bytes:       1 << 30,
			InodesKnown: true,
			Inodes:      transactionMinFreeInodes, // 刚好只剩 33 inode
		}, nil
	}
	if _, _, err := app.prepareBackupIndexSQLiteTmpDir(0); !errors.Is(err, backupstore.ErrCapacity) {
		t.Fatalf("low inodes must fail with ErrCapacity, got %v", err)
	}

	// 大型 Manifest.db（50 MiB）要求至少 16 MiB + 150 MiB 联合余量，仅剩 100 MiB 时必须拒绝。
	app.backupIndexTmpCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{
			BytesKnown:  true,
			Bytes:       100 << 20,
			InodesKnown: true,
			Inodes:      10000,
		}, nil
	}
	if _, _, err := app.prepareBackupIndexSQLiteTmpDir(50 << 20); !errors.Is(err, backupstore.ErrCapacity) {
		t.Fatalf("large manifest under 100 MiB free must fail with ErrCapacity, got %v", err)
	}

	// 余量充足时创建单次 0700 子目录并在 cleanup 后删除。
	app.backupIndexTmpCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{
			BytesKnown:  true,
			Bytes:       1 << 30,
			InodesKnown: true,
			Inodes:      10000,
		}, nil
	}
	runDir, cleanup, err := app.prepareBackupIndexSQLiteTmpDir(1 << 20)
	if err != nil {
		t.Fatalf("prepareBackupIndexSQLiteTmpDir: %v", err)
	}
	if !strings.HasPrefix(runDir, tmpRoot+string(filepath.Separator)) {
		t.Fatalf("runDir = %q, want under %q", runDir, tmpRoot)
	}
	info, err := os.Lstat(runDir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("runDir mode = %v err=%v, want 0700", info, err)
	}
	cleanup()
	if _, err := os.Lstat(runDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup must remove runDir: %v", err)
	}

	// 若 .tmp 被替换为符号链接，cleanupBackupIndexTmpDir 必须拒绝跟随。
	if err := os.RemoveAll(tmpRoot); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, tmpRoot); err != nil {
		t.Fatal(err)
	}
	if err := app.cleanupBackupIndexTmpDir(); err == nil {
		t.Fatal("cleanupBackupIndexTmpDir must reject symlink .tmp")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("symlink target was modified: %v", err)
	}
}

func TestReadLocalBackupIndexClassifiesEncryptedBeforeTmpDirCapacityCheck(t *testing.T) {
	base := t.TempDir()
	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = filepath.Join(base, "configs")
	cfg.BackupsRoot = filepath.Join(base, "backups")
	app := newApplicationWithRuntime(context.Background(), cfg)
	// 配置卷仅剩 22 MiB（低于 48 MiB 暂存门槛）。
	app.backupIndexTmpCapacity = func(string) (backupstore.Capacity, error) {
		return backupstore.Capacity{
			BytesKnown:  true,
			Bytes:       22 << 20,
			InodesKnown: true,
			Inodes:      10000,
		}, nil
	}

	backupDir := filepath.Join(cfg.BackupsRoot, "ENC-DEV")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifestPlist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>IsEncrypted</key><true/></dict></plist>`
	if err := os.WriteFile(filepath.Join(backupDir, "Manifest.plist"), []byte(manifestPlist), 0o600); err != nil {
		t.Fatal(err)
	}
	src := backupIndexSource{UDID: "ENC-DEV", Key: "current-ENC-DEV", Directory: backupDir}
	overview, produce, err := app.readLocalBackupIndex(context.Background(), src)
	if err != nil || overview.Encrypted == nil || !*overview.Encrypted {
		t.Fatalf("readLocalBackupIndex overview = %+v err=%v", overview, err)
	}
	prodErr := produce(func([]string) error { return nil })
	if !errors.Is(prodErr, errBackupIndexEncrypted) {
		t.Fatalf("encrypted backup under low configs space returned %v, want errBackupIndexEncrypted", prodErr)
	}
}
