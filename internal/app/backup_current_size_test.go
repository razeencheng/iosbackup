package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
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
		got, state := app.currentBackupBytes(udid, dir, true)
		if state == currentBackupSizeKnown {
			if got != want {
				t.Fatalf("current bytes = %d, want %d", got, want)
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("background measurement did not finish (state=%s)", state)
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
	t.Cleanup(app.closeCurrentBackupSize)
	dir := filepath.Join(t.TempDir(), "CONTROL")
	want := writeCurrentBackupFixture(t, dir, "hello", "world")
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("首次调用状态 = %s, want %s", state, currentBackupSizeMeasuring)
	}
	waitCurrentBackupBytes(t, app, "CONTROL", dir, want)
	// 命中缓存后不再扫描：重复调用应立刻返回同一结果。
	if got, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeKnown || got != want {
		t.Fatalf("cached lookup = %d/%s, want %d/%s", got, state, want, currentBackupSizeKnown)
	}
}

func TestCurrentBackupBytesInvalidatesWhenStatusChanges(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	t.Cleanup(app.closeCurrentBackupSize)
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
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("Status.plist 变化后旧值必须失效, got state=%s", state)
	}
	waitCurrentBackupBytes(t, app, "CONTROL", dir, second)
}

func TestCurrentBackupBytesWithoutStatusIsUnknown(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	t.Cleanup(app.closeCurrentBackupSize)
	dir := t.TempDir()
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeNone {
		t.Fatalf("缺少 Status.plist 时状态应为 %s, got %s", currentBackupSizeNone, state)
	}
	app.currentSizes.mu.Lock()
	busy := app.currentSizes.entries["CONTROL"]
	app.currentSizes.mu.Unlock()
	if busy != nil {
		t.Fatal("没有 Status.plist 时不应排队测量")
	}
}

func TestCurrentBackupBytesStatusChangesMidScanReleasesBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	app := &application{rootCtx: context.Background()}
	t.Cleanup(app.closeCurrentBackupSize)
	app.currentSizes.measure = func(ctx context.Context, dir string) (int64, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				return 0, errors.New("timed out waiting for release")
			}
			// 返回旧扫描结果，即使它早于取消完成也不应卡死或污染新代缓存。
			return 111, nil
		}
		return originalBackupSize(ctx, dir)
	}

	dir := filepath.Join(t.TempDir(), "CONTROL")
	_ = writeCurrentBackupFixture(t, dir, "first")
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("first state = %s, want %s", state, currentBackupSizeMeasuring)
	}
	<-started

	// 在扫描进行期间重写 Status.plist，并模拟轮询命中新 stamp。
	stamp, err := os.Stat(filepath.Join(dir, "Status.plist"))
	if err != nil {
		t.Fatal(err)
	}
	second := writeCurrentBackupFixture(t, dir, "first", "second-payload")
	if err = os.Chtimes(filepath.Join(dir, "Status.plist"), stamp.ModTime().Add(time.Minute), stamp.ModTime().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("mid-scan state = %s, want %s", state, currentBackupSizeMeasuring)
	}

	close(release)
	got := waitCurrentBackupBytes(t, app, "CONTROL", dir, second)
	if got != second {
		t.Fatalf("got %d, want %d", got, second)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected second scan after mid-scan stamp change, calls=%d", calls.Load())
	}
}

func TestCurrentBackupBytesBackoffStartsAtFailureCompletion(t *testing.T) {
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}

	var calls atomic.Int32
	scanDone := make(chan struct{}, 4)
	app := &application{rootCtx: context.Background()}
	t.Cleanup(app.closeCurrentBackupSize)
	app.currentSizes.now = getNow
	app.currentSizes.retryGap = 10 * time.Minute
	app.currentSizes.measure = func(ctx context.Context, dir string) (int64, error) {
		defer func() { scanDone <- struct{}{} }()
		if calls.Add(1) == 1 {
			// 模拟耗时超过 10 分钟的超时失败：退避必须从失败完成时间开始算。
			advance(15 * time.Minute)
			return 0, context.DeadlineExceeded
		}
		return originalBackupSize(ctx, dir)
	}

	dir := filepath.Join(t.TempDir(), "CONTROL")
	want := writeCurrentBackupFixture(t, dir, "retry-payload")

	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("initial state = %s, want %s", state, currentBackupSizeMeasuring)
	}
	<-scanDone

	// 等待 worker 退出并释放 busy。
	deadline := time.Now().Add(5 * time.Second)
	for {
		app.currentSizes.mu.Lock()
		busy := app.currentSizes.entries["CONTROL"].busy
		app.currentSizes.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not release busy")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 刚失败完成，即便已经比开始时间过去了 15 分钟，退避期内也不得立即重试。
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeUnavailable {
		t.Fatalf("during backoff state = %s, want %s", state, currentBackupSizeUnavailable)
	}
	advance(9 * time.Minute)
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeUnavailable {
		t.Fatalf("at +9m state = %s, want %s", state, currentBackupSizeUnavailable)
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected retry during backoff: calls=%d", calls.Load())
	}

	// 满 10 分钟退避后允许重新排队并成功测出大小。
	advance(time.Minute)
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("after backoff state = %s, want %s", state, currentBackupSizeMeasuring)
	}
	<-scanDone
	waitCurrentBackupBytes(t, app, "CONTROL", dir, want)
}

func TestCurrentBackupBytesQueueTimeoutRecordsBackoffAndCloseWaits(t *testing.T) {
	app := &application{rootCtx: context.Background()}
	app.currentSizes.slot = make(chan struct{}, 1)
	app.currentSizes.slot <- struct{}{} // 占满并发槽位，模拟排队阻塞。

	// 场景 1：排队等待槽位期间超时，必须记录 retryAfter 退避，避免下一次轮询立即重排。
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	app.currentSizes.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	dir := filepath.Join(t.TempDir(), "TIMEOUT")
	_ = writeCurrentBackupFixture(t, dir, "payload")

	// 直接以已超时的 DeadlineExceeded context 调用 measureCurrentBackup。
	app.currentSizes.mu.Lock()
	stamp := backupCurrentSizeStat(dir)
	done := make(chan struct{})
	app.currentSizes.entries = map[string]*backupCurrentSizeEntry{
		"TIMEOUT": {dir: dir, stamp: stamp, busy: true, gen: 1, workerID: 1, done: done},
	}
	app.currentSizes.wg.Add(1)
	app.currentSizes.mu.Unlock()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	app.measureCurrentBackup("TIMEOUT", dir, stamp, 1, 1, ctx, cancel, done, app.currentSizes.slot, originalBackupSize)
	if _, state := app.currentBackupBytes("TIMEOUT", dir, true); state != currentBackupSizeUnavailable {
		t.Fatalf("after queue deadline exceeded state = %s, want %s", state, currentBackupSizeUnavailable)
	}

	// 场景 2：closeCurrentBackupSize 必须取消并等待在途阻塞任务退出后才返回。
	started := make(chan struct{})
	exited := make(chan struct{})
	<-app.currentSizes.slot // 释放槽位让新任务进入 measureFn
	app.currentSizes.measure = func(ctx context.Context, _ string) (int64, error) {
		close(started)
		<-ctx.Done()
		close(exited)
		return 0, ctx.Err()
	}
	dir2 := filepath.Join(t.TempDir(), "CLOSE")
	_ = writeCurrentBackupFixture(t, dir2, "payload")
	if _, state := app.currentBackupBytes("CLOSE", dir2, true); state != currentBackupSizeMeasuring {
		t.Fatalf("close test initial state = %s, want %s", state, currentBackupSizeMeasuring)
	}
	<-started
	app.closeCurrentBackupSize()
	select {
	case <-exited:
	default:
		t.Fatal("closeCurrentBackupSize returned before worker exited")
	}
}

func TestCurrentBackupBytesRejectsSymlinkStatusAndRespectsBusy(t *testing.T) {
	app := &application{
		rootCtx:          context.Background(),
		backupInProgress: map[string]bool{},
	}
	t.Cleanup(app.closeCurrentBackupSize)
	root := t.TempDir()
	target := filepath.Join(root, "real.plist")
	if err := os.WriteFile(target, []byte("<plist/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "CONTROL")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "Status.plist")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, state := app.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeNone {
		t.Fatalf("symlink Status.plist state = %s, want %s", state, currentBackupSizeNone)
	}

	// allowStart=false（例如备份进行中）不应触发扫描，也不应分配空条目。
	normalDir := filepath.Join(root, "NORMAL")
	_ = writeCurrentBackupFixture(t, normalDir, "data")
	if _, state := app.currentBackupBytes("CONTROL", normalDir, false); state != currentBackupSizeMeasuring {
		t.Fatalf("allowStart=false state = %s, want %s", state, currentBackupSizeMeasuring)
	}
	app.currentSizes.mu.Lock()
	entry := app.currentSizes.entries["CONTROL"]
	app.currentSizes.mu.Unlock()
	if entry != nil {
		t.Fatal("allowStart=false 且无缓存条目时不应写入空条目或启动后台测量")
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
			if state, _ := body["current_bytes_state"].(string); state != currentBackupSizeKnown {
				t.Fatalf("current_bytes_state = %v, want %s", body["current_bytes_state"], currentBackupSizeKnown)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("接口未在限期内给出 current_bytes")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBackupHistoryReportsWorkDirAfterDisablingAndDeletingPoints(t *testing.T) {
	a := historyTestApp(t)
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)
	h := a.setupRoutes()

	// 1. 先以历史开启完成一次备份，再将策略改为关闭。
	historyCommand(t, a, "finished", "first-history-payload", 0, nil)
	if err := a.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: false, Count: 2}, nil); err != nil {
		t.Fatal(err)
	}

	// 2. 删除唯一的历史点，使 total == 0，并在 work/ 中写入新备份内容以及在旧根目录放置干扰旧备份。
	points := historyPoints(t, a)
	if len(points) != 1 {
		t.Fatalf("expected 1 point, got %d", len(points))
	}
	var point backupstore.Point
	for _, p := range points {
		point = p
	}
	s, err := a.backupStorage.store(point.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	w := historyRequest(t, a, h, http.MethodDelete, "/api/backup-point/"+point.ID+"?udid=CONTROL", map[string]any{"revision": c.Revision, "confirm": point.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("delete point failed: %d %s", w.Code, w.Body)
	}

	st, err := a.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	workStore, err := a.backupStorage.store(st.WritableStore)
	if err != nil {
		t.Fatal(err)
	}
	work, err := workStore.WorkLocation(st.WritableID)
	if err != nil {
		t.Fatal(err)
	}
	_ = writeCurrentBackupFixture(t, work.Directory, "active-work-payload-that-is-different-size")
	want, err := originalBackupSize(context.Background(), work.Directory)
	if err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(a.configs["CONTROL"].BackupDirectory, "CONTROL")
	_ = writeCurrentBackupFixture(t, staleDir, "stale-directory-with-a-completely-different-size-to-detect-wrong-path")

	// 删点并写入 work.Directory 后，接口必须统计 work/ 而不是旧根目录的干扰备份。
	deadline := time.Now().Add(10 * time.Second)
	for {
		body := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
		if known, _ := body["current_bytes_known"].(bool); known {
			got := int64(body["current_bytes"].(float64))
			if got != want {
				t.Fatalf("current_bytes = %d, want work dir %d (stale dir interference)", got, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("接口未给出禁用后 work 目录的 current_bytes")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBackupHistorySkipsCurrentBytesWhenDeletedRemovedOrBusy(t *testing.T) {
	a := historyTestApp(t)
	a.configs["CONTROL"].History = backupstore.Policy{Count: 2}
	dir := filepath.Join(a.configs["CONTROL"].BackupDirectory, "CONTROL")
	_ = writeCurrentBackupFixture(t, dir, "payload")
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)
	h := a.setupRoutes()

	// busy=true 时允许读取状态但不应启动新的扫描。
	a.mu.Lock()
	a.backupInProgress["CONTROL"] = true
	a.mu.Unlock()
	body := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	if known, _ := body["current_bytes_known"].(bool); known {
		t.Fatal("busy 时不应直接返回已测大小")
	}
	a.currentSizes.mu.Lock()
	entry := a.currentSizes.entries["CONTROL"]
	a.currentSizes.mu.Unlock()
	if entry != nil {
		t.Fatal("backupInProgress 时不应写入条目或排队扫描")
	}

	// 释放 busy 后正常测量，再验证 beginBackupIndexWrite 会取消并等待在途扫描退出、清理缓存。
	a.mu.Lock()
	delete(a.backupInProgress, "CONTROL")
	a.mu.Unlock()
	waitCurrentBackupBytes(t, a, "CONTROL", dir, writeCurrentBackupFixture(t, dir, "payload"))

	started := make(chan struct{})
	exited := make(chan struct{})
	a.currentSizes.measure = func(ctx context.Context, _ string) (int64, error) {
		close(started)
		<-ctx.Done()
		close(exited)
		return 0, ctx.Err()
	}
	stamp, err := os.Stat(filepath.Join(dir, "Status.plist"))
	if err != nil {
		t.Fatal(err)
	}
	_ = writeCurrentBackupFixture(t, dir, "payload-next")
	if err = os.Chtimes(filepath.Join(dir, "Status.plist"), stamp.ModTime().Add(2*time.Minute), stamp.ModTime().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, state := a.currentBackupBytes("CONTROL", dir, true); state != currentBackupSizeMeasuring {
		t.Fatalf("expected measuring before write, got %s", state)
	}
	<-started

	a.beginBackupIndexWrite("CONTROL", a.configs["CONTROL"].BackupDirectory, true)
	select {
	case <-exited:
	default:
		t.Fatal("beginBackupIndexWrite 必须等待在途大小扫描退出后才返回")
	}
	a.finishBackupIndexWrite("CONTROL", false, false)
	a.currentSizes.mu.Lock()
	afterWrite := a.currentSizes.entries["CONTROL"]
	a.currentSizes.mu.Unlock()
	if afterWrite != nil {
		t.Fatal("beginBackupIndexWrite 应作废并清理缓存条目")
	}

	// CurrentDeleted=true 时即使旧根目录仍有残留目录也不得扫描。
	if err := a.backupStorage.saveDevice("CONTROL", historyDeviceState{
		EpochID:        "0123456789abcdef0123456789abcdef",
		Phase:          "disabled",
		Count:          2,
		Root:           filepath.Clean(a.configs["CONTROL"].BackupDirectory),
		StoreID:        "0123456789abcdef0123456789abcdef",
		CurrentDeleted: true,
		DeletedAt:      a.nowTime().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	body = consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	if state, _ := body["current_bytes_state"].(string); state != currentBackupSizeNone {
		t.Fatalf("CurrentDeleted state = %v, want %s", body["current_bytes_state"], currentBackupSizeNone)
	}

	// removed=true 时不得扫描。
	a.mu.Lock()
	now := a.nowTime()
	a.configs["CONTROL"].RemovedAt = &now
	a.mu.Unlock()
	body = consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	if state, _ := body["current_bytes_state"].(string); state != currentBackupSizeNone {
		t.Fatalf("removed device state = %v, want %s", body["current_bytes_state"], currentBackupSizeNone)
	}
}

func TestBackupStorageCreateFailureRollbackAndDisableRecovery(t *testing.T) {
	// 场景 1a：首次 m.save() 原子写入前失败，应回滚内存登记以便写盘恢复后可重试。
	saveRoot := t.TempDir()
	mSave := newBackupStorage(filepath.Join(saveRoot, "history-stores.json"), testPlistLimit)
	t.Cleanup(func() { _ = mSave.close() })
	mSave.write = func(string, []byte, os.FileMode) error { return errors.New("transient write error") }
	if _, err := mSave.create(context.Background(), saveRoot, "PHONE"); err == nil {
		t.Fatal("expected save failure")
	}
	if len(mSave.locations.Stores) != 0 || len(mSave.unavailable) != 0 {
		t.Fatalf("pre-rename save failure should roll back: stores=%d unavailable=%d", len(mSave.locations.Stores), len(mSave.unavailable))
	}
	mSave.write = nil
	if id, err := mSave.create(context.Background(), saveRoot, "PHONE"); err != nil || id == "" {
		t.Fatalf("retry create after save recovery failed: id=%q err=%v", id, err)
	}

	// 场景 1b：m.save() 成功后创建目录前失败（.iosbackup-history 为指向空目录的符号链接，越过 L193 后在 root.Lstat 触发 ErrUnsafe），
	// 应进入 failCreate 并回滚 store 登记与注册表文件。
	root := t.TempDir()
	blockedRoot := filepath.Join(root, "blocked")
	linkTarget := filepath.Join(root, "link-target")
	if err := os.MkdirAll(blockedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(blockedRoot, ".iosbackup-history")
	if err := os.Symlink(linkTarget, blocker); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	m := newBackupStorage(filepath.Join(root, "history-stores.json"), testPlistLimit)
	t.Cleanup(func() { _ = m.close() })
	_, createErr := m.create(context.Background(), blockedRoot, "PHONE")
	if !errors.Is(createErr, backupstore.ErrUnsafe) {
		t.Fatalf("expected ErrUnsafe from root.Lstat inside failCreate, got %v", createErr)
	}
	if len(m.locations.Stores) != 0 || len(m.unavailable) != 0 {
		t.Fatalf("pre-mkdir failCreate should roll back cleanly: stores=%d unavailable=%d", len(m.locations.Stores), len(m.unavailable))
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	id, err := m.create(context.Background(), blockedRoot, "PHONE")
	if err != nil || id == "" {
		t.Fatalf("retry create after removing blocker failed: id=%q err=%v", id, err)
	}

	// 场景 2：即使初始 store 已不可用但尚未产生 EpochID，后端也只允许通过 HTTP 关闭历史，禁止仅改份数，
	// 关闭后可正常执行原地备份。
	a := newBackupControlTestApp(t)
	if err := a.recoverBackupStorage(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.closeBackupIndex()
		_ = a.backupStorage.close()
	})
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)
	h := a.setupRoutes()

	a.configs["CONTROL"].History = backupstore.Policy{Enabled: true, Count: 2}
	brokenID, err := backupstore.NewID()
	if err != nil {
		t.Fatal(err)
	}
	a.backupStorage.mu.Lock()
	a.backupStorage.locations.Stores = append(a.backupStorage.locations.Stores, historyLocation{
		ID:   brokenID,
		UDID: "CONTROL",
		Path: filepath.Join(a.paths.BackupsRoot, ".iosbackup-history", "v1", "CONTROL"),
	})
	a.backupStorage.unavailable[brokenID] = errors.New("fsync unsupported")
	a.backupStorage.mu.Unlock()

	body := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	if canEdit, _ := body["can_edit_policy"].(bool); !canEdit {
		t.Fatalf("expected can_edit_policy=true when st.EpochID is empty, got %v", body["can_edit_policy"])
	}

	// 保持历史开启并仅改份数：预览、HTTP 保存与直接调用都必须拒绝，避免持久化 HistoryPolicyPending 后卡死。
	wCount := historyRequest(t, a, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": true, "count": 5},
	})
	if wCount.Code == http.StatusOK {
		t.Fatalf("expected policy-preview enabled=true count edit to fail with unavailable store, got 200: %s", wCount.Body)
	}
	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: true, Count: 5}, nil); err == nil {
		t.Fatal("expected applyHistoryPolicy enabled=true to fail with unavailable store")
	}
	if a.configs["CONTROL"].HistoryPolicyPending {
		t.Fatal("failed count edit must not leave HistoryPolicyPending=true")
	}

	// 即使此前已持久化 HistoryPolicyPending=true（例如改份数后首次建库失败），无纪元时仍应允许通过 HTTP 关闭历史退出卡死。
	a.mu.Lock()
	a.configs["CONTROL"].History = backupstore.Policy{Enabled: true, Count: 5}
	a.configs["CONTROL"].HistoryPolicyPending = true
	a.mu.Unlock()
	if body = consoleResponse(t, a, h, "/api/backup-history/CONTROL"); body["can_edit_policy"] != true {
		t.Fatalf("expected can_edit_policy=true to escape pending initial failure, got %v", body["can_edit_policy"])
	}

	// 走完整 HTTP policy-preview -> PUT policy 关闭历史，应成功进入原地备份模式。
	wPreview := historyRequest(t, a, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
	})
	if wPreview.Code != http.StatusOK {
		t.Fatalf("disable preview failed: %d %s", wPreview.Code, wPreview.Body)
	}
	var previewResp map[string]any
	if err := json.Unmarshal(wPreview.Body.Bytes(), &previewResp); err != nil {
		t.Fatal(err)
	}
	wDisable := historyRequest(t, a, h, http.MethodPut, "/api/backup-history/CONTROL/policy", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
		"token":  previewResp["token"],
	})
	if wDisable.Code != http.StatusAccepted {
		t.Fatalf("disable PUT failed: %d %s", wDisable.Code, wDisable.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
		op, _ := status["policy_operation"].(map[string]any)
		if op != nil && op["state"] == "succeeded" {
			break
		}
		if op != nil && op["state"] == "failed" {
			t.Fatalf("disable policy operation failed: %#v", op)
		}
		if time.Now().After(deadline) {
			t.Fatalf("disable policy operation did not finish: %#v", op)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := a.PerformBackup("CONTROL"); err != nil {
		t.Fatalf("in-place backup after HTTP disabling history failed: %v", err)
	}
	// 退回原地备份后，即便存在未建纪元的失效 store 记录，仍应能统计当前备份集大小。
	inPlaceDir := filepath.Join(a.configs["CONTROL"].BackupDirectory, "CONTROL")
	wantBytes := writeCurrentBackupFixture(t, inPlaceDir, "recovered-in-place")
	deadline = time.Now().Add(10 * time.Second)
	for {
		status := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
		if known, _ := status["current_bytes_known"].(bool); known {
			if bytesKnown, _ := status["bytes_known"].(bool); !bytesKnown {
				t.Fatalf("expected bytes_known=true when EpochID is empty, got %v", status["bytes_known"])
			}
			if got := int64(status["current_bytes"].(float64)); got != wantBytes {
				t.Fatalf("recovered in-place current_bytes = %d, want %d", got, wantBytes)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recovered in-place current_bytes did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDisableHistorySucceedsWhenEnablingNewDeviceHasNoLegacyBackup(t *testing.T) {
	a := historyTestApp(t)
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)
	h := a.setupRoutes()

	// 模拟新设备首次开启历史在写入 enabling 状态后中断，且磁盘上没有任何旧 <root>/<udid> 目录。
	id, err := a.backupStorage.create(context.Background(), a.configs["CONTROL"].BackupDirectory, "CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.backupStorage.saveDevice("CONTROL", historyDeviceState{
		EpochID: "0123456789abcdef0123456789abcdef",
		Phase:   "enabling",
		Count:   2,
		Root:    filepath.Clean(a.configs["CONTROL"].BackupDirectory),
		StoreID: id,
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: false, Count: 2}, nil); err != nil {
		t.Fatalf("disabling interrupted new device failed: %v", err)
	}
	st, err := a.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != "disabled" || st.WritableID == "" {
		t.Fatalf("unexpected state after disable: %+v", st)
	}
	if body := consoleResponse(t, a, h, "/api/backup-history/CONTROL"); body["phase"] != "disabled" {
		t.Fatalf("HTTP phase = %v, want disabled", body["phase"])
	}

	// 子场景：若此前已落盘 Phase="disabling", TransitionSource="legacy" 但磁盘上并无 <root>/<udid>，
	// 重试关闭历史也必须创建可用的 work/<id>/<udid> 目录，后续 WorkLocation 与备份不能报错。
	if err := a.backupStorage.saveDevice("CONTROL", historyDeviceState{
		EpochID:          "0123456789abcdef0123456789abcdef",
		Phase:            "disabling",
		TransitionSource: "legacy",
		Count:            2,
		Root:             filepath.Clean(a.configs["CONTROL"].BackupDirectory),
		StoreID:          id,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: false, Count: 2}, nil); err != nil {
		t.Fatalf("retrying disabling+legacy with missing dir failed: %v", err)
	}
	st, err = a.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	store, err := a.backupStorage.store(st.WritableStore)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WorkLocation(st.WritableID); err != nil {
		t.Fatalf("WorkLocation after disabling+legacy retry failed: %v", err)
	}
	historyCommand(t, a, "finished", "after-disabling-retry", 0, nil)
	if err := a.PerformBackup("CONTROL"); err != nil {
		t.Fatalf("backup after disabling+legacy retry failed: %v", err)
	}
}

func TestDisableThenReenableHistoryOnEmptyNewDeviceCreatesNoPhantomPoint(t *testing.T) {
	a := historyTestApp(t)
	if err := a.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.closeHistoryHTTP)

	// 模拟从未备份的新设备：先建立存储并处于 enabling，关闭历史后再重新开启历史。
	id, err := a.backupStorage.create(context.Background(), a.configs["CONTROL"].BackupDirectory, "CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.backupStorage.saveDevice("CONTROL", historyDeviceState{
		EpochID: "0123456789abcdef0123456789abcdef",
		Phase:   "enabling",
		Count:   2,
		Root:    filepath.Clean(a.configs["CONTROL"].BackupDirectory),
		StoreID: id,
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: false, Count: 2}, nil); err != nil {
		t.Fatalf("disable empty device failed: %v", err)
	}
	if err := a.applyHistoryPolicy(context.Background(), "CONTROL", backupstore.Policy{Enabled: true, Count: 2}, nil); err != nil {
		t.Fatalf("re-enable empty device failed: %v", err)
	}
	if pts := historyPoints(t, a); len(pts) != 0 {
		t.Fatalf("expected 0 history points after disable+reenable on empty device, got %d: %+v", len(pts), pts)
	}
	// 已激活历史但尚无任何恢复点的空闲新设备，应返回 backup_index_missing 而非 api.busy，
	// 且 /api/backup-index 应返回 200 missing 而非 400 api.invalid_udid。
	h := a.setupRoutes()
	body := consoleResponse(t, a, h, "/api/backup-history/CONTROL")
	src, _ := body["current_source"].(map[string]any)
	if src["kind"] != "missing" || src["error_code"] != i18n.BackupIndexMissing {
		t.Fatalf("expected missing/backup_index_missing for empty active device, got %+v", src)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/backup-index/CONTROL", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"missing"`) {
		t.Fatalf("expected 200 missing from /api/backup-index for empty active device, got %d: %s", w.Code, w.Body.String())
	}

	// backupStorage.create 在 m.uncertain=true 时必须拒绝创建。
	a.backupStorage.mu.Lock()
	a.backupStorage.uncertain = true
	a.backupStorage.mu.Unlock()
	if _, err := a.backupStorage.create(context.Background(), a.configs["CONTROL"].BackupDirectory, "OTHER-1"); !errors.Is(err, backupstore.ErrUncertain) {
		t.Fatalf("expected ErrUncertain from create when uncertain, got %v", err)
	}
}
