package app

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
)

func newerPointTime(old time.Time) time.Time {
	now := time.Now().UTC()
	if !now.After(old) {
		time.Sleep(time.Until(old) + 2*time.Millisecond)
		now = time.Now().UTC()
	}
	return now
}

func TestColdStartBackgroundResumePublishesWithoutNilMapDeadlock(t *testing.T) {
	fresh := newApplication()
	if fresh.backupCheckResults == nil ||
		fresh.backupIndexStatuses == nil ||
		fresh.historyReviewInProgress == nil ||
		fresh.backupChecks == nil ||
		fresh.backupJobs == nil ||
		fresh.backupHolds == nil ||
		fresh.networkRecovery == nil ||
		fresh.networkRegistrations == nil ||
		fresh.wifiSyncAttempted == nil {
		t.Fatal("newApplication must initialize all application map fields")
	}

	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	newerAt := newerPointTime(oldPoint.CompletedAt)
	work := stageSealingWorkWithReason(t, store, oldPoint, "cold-start-resumed", backupstore.SealingReasonTransferConfirmed, newerAt)

	restartBackupStorage(t, app)
	// 显式清空内存结果缓存以复现冷启动/未初始化 map 场景：bindPointCheckResult 不得 panic 或自死锁 app.mu。
	app.mu.Lock()
	app.backupCheckResults = nil
	app.mu.Unlock()

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
	})

	// 使用 TryRLock 避免万一 app.mu 自死锁回归时测试挂满默认 10m 超时，而是 5s 内确定失败。
	var gotCheck backupCheckResult
	waitCondition(t, 5*time.Second, "cold-start auto-resume publish and check binding", func() bool {
		if !app.mu.TryRLock() {
			return false
		}
		check, hasCheck := app.backupCheckResults["CONTROL"]
		app.mu.RUnlock()
		if !hasCheck {
			return false
		}
		if app.sealingOperationSnapshot("CONTROL") != nil {
			return false
		}
		gotCheck = check
		return true
	})

	if gotCheck.SourceRef != "point:"+work.ID || gotCheck.Freshness != "current" {
		t.Fatalf("unexpected bound check result: %+v (want source_ref=point:%s freshness=current)", gotCheck, work.ID)
	}

	restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := restartedStore.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	published, ok := catalog.Points[work.ID]
	if !ok || published.State != "normal" {
		t.Fatalf("expected published normal point %s, got ok=%v point=%+v", work.ID, ok, published)
	}
}

func TestHandleEventsExitsPromptlyOnRootCtxCancel(t *testing.T) {
	// 1. 验证连接前 rootCtx 已取消时直接早退，不占用 sseLimiter 与 hub 订阅。
	canceledCtx, cancelAlready := context.WithCancel(context.Background())
	cancelAlready()
	appCanceled := newApplicationWithRuntime(canceledCtx, defaultRuntimeConfig())
	appCanceled.hub = newEventHub()
	rr := httptest.NewRecorder()
	appCanceled.handleEvents(rr, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	if rr.Body.Len() != 0 {
		t.Fatalf("expected empty body when rootCtx already canceled, got %q", rr.Body.String())
	}
	if appCanceled.hub.clientCount() != 0 {
		t.Fatalf("expected 0 hub clients after early exit, got %d", appCanceled.hub.clientCount())
	}

	// 2. 验证活跃 SSE 长连接在 SIGTERM（rootCtx 取消）后迅速退出，且回收 hub 订阅与 sseLimiter 计数。
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	app := newApplicationWithRuntime(rootCtx, defaultRuntimeConfig())
	app.hub = newEventHub()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/events", app.handleEvents)
	srv := newHTTPServer("127.0.0.1:0", mux)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ln)
	}()
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		cancelRoot()
		client.CloseIdleConnections()
		_ = srv.Close()
		<-serveDone
	})

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/api/events", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer resp.Body.Close()

	// 确认已收到首帧 SSE 数据，证明连接处于长驻循环态。
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: ") {
		t.Fatalf("expected initial SSE data frame, got line=%q err=%v", line, err)
	}

	// 模拟 SIGTERM：先取消 rootCtx，再执行 server.Shutdown，必须在 2s 截止时间内完成而非卡满 10s。
	cancelRoot()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("server.Shutdown blocked by active SSE: %v", err)
	}
	if got := app.hub.clientCount(); got != 0 {
		t.Fatalf("expected hub clients released after shutdown, got %d", got)
	}
	app.sseLimiter.mu.Lock()
	remainingSSE := app.sseLimiter.total
	app.sseLimiter.mu.Unlock()
	if remainingSSE != 0 {
		t.Fatalf("expected sseLimiter total=0 after shutdown, got %d", remainingSSE)
	}
}

func TestRestoreRemovedDeviceWakesSealingResumeLoop(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	newerAt := newerPointTime(oldPoint.CompletedAt)
	work := stageSealingWorkWithReason(t, store, oldPoint, "wake-after-restore", backupstore.SealingReasonTransferConfirmed, newerAt)

	// 将设备标记为已移除，模拟重启后封存被移除态跳过并进入等待唤醒态。
	removedAt := time.Now().UTC()
	app.mu.Lock()
	cfg := cloneBackupConfig(app.configs["CONTROL"])
	cfg.RemovedAt = &removedAt
	app.configs["CONTROL"] = cfg
	app.mu.Unlock()
	if err := app.configStore.Put(*cfg); err != nil {
		t.Fatalf("save removed config: %v", err)
	}

	restartBackupStorage(t, app)
	// 排空 restartBackupStorage 预置的 wakeCh 令牌，确保 loop 完成首轮扫描后确定阻塞在 <-c.wakeCh（消除假绿）。
	c := app.sealingController()
	select {
	case <-c.wakeCh:
	default:
	}

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
	})

	// 确定性等待续封循环完成首轮扫描并进入空闲阻塞态。
	waitCondition(t, 5*time.Second, "sealing loop initial idle pass while device removed", func() bool {
		return c.idlePasses.Load() >= 1
	})
	restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	beforeCat, err := restartedStore.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, published := beforeCat.Points[work.ID]; published {
		t.Fatalf("removed device sealing work %s must not publish while removed", work.ID)
	}

	// 恢复设备后，应自动唤醒续封循环完成发布、清空封存快照、绑定检查结果并单调推进 LastBackup。
	if err := app.restoreRemovedDevice("CONTROL"); err != nil {
		t.Fatalf("restoreRemovedDevice: %v", err)
	}

	waitCondition(t, 5*time.Second, "sealing publish, check binding, and snapshot clear after restoreRemovedDevice", func() bool {
		if app.sealingOperationSnapshot("CONTROL") != nil {
			return false
		}
		app.mu.RLock()
		gotCheck, hasCheck := app.backupCheckResults["CONTROL"]
		gotCfg := app.configs["CONTROL"]
		app.mu.RUnlock()
		if !hasCheck || gotCheck.SourceRef != "point:"+work.ID || gotCfg == nil || !gotCfg.LastBackup.Equal(newerAt) {
			return false
		}
		cat, snapErr := restartedStore.Snapshot()
		if snapErr != nil {
			return false
		}
		pt, ok := cat.Points[work.ID]
		return ok && pt.State == "normal"
	})
}

func TestRemoveDeviceFailureRollbackWakesSealingResumeLoop(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	newerAt := newerPointTime(oldPoint.CompletedAt)
	work := stageSealingWorkWithReason(t, store, oldPoint, "wake-after-remove-rollback", backupstore.SealingReasonTransferConfirmed, newerAt)

	restartBackupStorage(t, app)
	c := app.sealingController()
	select {
	case <-c.wakeCh:
	default:
	}

	// 模拟 removeDevice 进行中（deviceRemovalPending=true）导致首轮续封跳过该设备并阻塞在 wakeCh。
	app.mu.Lock()
	app.deviceRemovalPending["CONTROL"] = true
	app.mu.Unlock()

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
	})

	waitCondition(t, 5*time.Second, "sealing loop idle while device removal pending", func() bool {
		return c.idlePasses.Load() >= 1
	})

	// 清除手工标记并把 configStore 指向不可写路径，使 removeDevice 在 Put 阶段失败回滚并触发 wake()。
	app.mu.Lock()
	delete(app.deviceRemovalPending, "CONTROL")
	app.mu.Unlock()
	badParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	origStore := app.configStore
	app.configStore = newBackupConfigStore(filepath.Join(badParent, "backup_configs.json"), []string{app.paths.BackupsRoot})
	if _, err := app.removeDevice("CONTROL"); err == nil {
		t.Fatal("expected removeDevice to fail when configStore.Put cannot write")
	}
	app.configStore = origStore

	restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	waitCondition(t, 5*time.Second, "sealing publish after removeDevice failure rollback wake", func() bool {
		if app.sealingOperationSnapshot("CONTROL") != nil {
			return false
		}
		cat, snapErr := restartedStore.Snapshot()
		if snapErr != nil {
			return false
		}
		pt, ok := cat.Points[work.ID]
		return ok && pt.State == "normal"
	})
}
