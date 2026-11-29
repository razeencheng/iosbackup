package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
)

// writeCurrentBackupFixture 造一个最小可扫描的原地备份目录，返回其逻辑字节数。
func writeCurrentBackupFixture(t *testing.T, dir string, payloads ...string) int64 {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) int64 {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return int64(len(data))
	}
	total := write("Status.plist", `<plist><dict><key>SnapshotState</key><string>new</string></dict></plist>`)
	total += write("Manifest.plist", `<plist><dict/></plist>`)
	total += write("Info.plist", `<plist><dict/></plist>`)
	for i, payload := range payloads {
		total += write(fmt.Sprintf("payload-%d", i), payload)
	}
	return total
}

func waitCurrentBackupBytes(t *testing.T, app *application, udid, dir string, want int64) int64 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, known := app.currentBackupBytes(udid, dir)
		if known {
			if got != want {
				t.Fatalf("current bytes = %d, want %d", got, want)
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatal("background measurement did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDefaultBackupConfigEnablesHistory(t *testing.T) {
	app := &application{}
	cfg := app.defaultBackupConfig("CONTROL", "Phone")
	if !cfg.History.Enabled {
		t.Fatal("新设备默认应开启历史保留，否则列表恒为空、合计恒为 0")
	}
	if cfg.History.Count != 2 {
		t.Fatalf("default count = %d, want 2", cfg.History.Count)
	}
}

func TestCurrentBackupBytesMeasuresInBackground(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	dir := filepath.Join(t.TempDir(), "CONTROL")
	want := writeCurrentBackupFixture(t, dir, "hello", "world")
	if _, known := app.currentBackupBytes("CONTROL", dir); known {
		t.Fatal("首次调用必须返回未知，测量应在后台排队")
	}
	waitCurrentBackupBytes(t, app, "CONTROL", dir, want)
	// 命中缓存后不再扫描：重复调用应立刻返回同一结果。
	if got, known := app.currentBackupBytes("CONTROL", dir); !known || got != want {
		t.Fatalf("cached lookup = %d/%v, want %d/true", got, known, want)
	}
}

func TestCurrentBackupBytesInvalidatesWhenStatusChanges(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	dir := filepath.Join(t.TempDir(), "CONTROL")
	first := writeCurrentBackupFixture(t, dir, "small")
	waitCurrentBackupBytes(t, app, "CONTROL", dir, first)

	// 下一次备份会重写 Status.plist；大小必须随之失效并重新测量。
	stamp, err := os.Stat(filepath.Join(dir, "Status.plist"))
	if err != nil {
		t.Fatal(err)
	}
	second := writeCurrentBackupFixture(t, dir, "small", "a much larger payload than before")
	if err = os.Chtimes(filepath.Join(dir, "Status.plist"), stamp.ModTime().Add(time.Minute), stamp.ModTime().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, known := app.currentBackupBytes("CONTROL", dir); known {
		t.Fatal("Status.plist 变化后旧值必须失效")
	}
	waitCurrentBackupBytes(t, app, "CONTROL", dir, second)
}

func TestCurrentBackupBytesWithoutStatusIsUnknown(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	dir := t.TempDir()
	if _, known := app.currentBackupBytes("CONTROL", dir); known {
		t.Fatal("缺少 Status.plist 时不应给出大小")
	}
	app.currentSizes.mu.Lock()
	busy := app.currentSizes.entries["CONTROL"]
	app.currentSizes.mu.Unlock()
	if busy != nil {
		t.Fatal("没有 Status.plist 时不应排队测量")
	}
}

func TestBackupHistoryReportsCurrentBytesWhenHistoryOff(t *testing.T) {
	a := historyTestApp(t)
	a.configs["CONTROL"].History = backupstore.Policy{Count: 2}
	dir := filepath.Join(a.configs["CONTROL"].BackupDirectory, "CONTROL")
	want := writeCurrentBackupFixture(t, dir, "payload")
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)
	h := a.setupRoutes()

	body := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	if total, _ := body["total"].(float64); total != 0 {
		t.Fatalf("total = %v, want 0", body["total"])
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		body = consoleResponse(t, a, h, "/api/backup-history/CONTROL")
		if known, _ := body["current_bytes_known"].(bool); known {
			if got, _ := body["current_bytes"].(float64); int64(got) != want {
				t.Fatalf("current_bytes = %v, want %d", body["current_bytes"], want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("接口未在限期内给出 current_bytes")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
