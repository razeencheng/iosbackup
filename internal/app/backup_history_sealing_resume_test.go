package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
)

func waitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func stageSealingWorkWithReason(t *testing.T, store *backupstore.Store, basePoint backupstore.Point, payload, reason string, completedAt time.Time) backupstore.Work {
	t.Helper()
	work, err := store.NewWork("sealing-pr2-job")
	if err != nil {
		t.Fatalf("NewWork: %v", err)
	}
	writeHistoryBackup(t, work.Directory, "finished", payload)
	staged := basePoint
	staged.ID = ""
	staged.State = "pending"
	staged.Bytes = 0
	staged.BytesKnown = false
	staged.CompletedAt = completedAt.UTC()
	staged.Day = completedAt.In(time.UTC).Format("2006-01-02")
	staged.Timezone = "UTC"
	staged.Check = backupstore.Check{
		State:     "unavailable",
		Scope:     "quick",
		Reason:    reason,
		CheckedAt: completedAt.UTC(),
	}
	if err := store.StageSealing(work.ID, staged); err != nil {
		t.Fatalf("StageSealing: %v", err)
	}
	return work
}

func TestIssue62BackgroundAutoResumePublishesAndLiftsGate(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	newerAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	work := stageSealingWorkWithReason(t, store, oldPoint, "resumed-payload", backupstore.SealingReasonTransferConfirmed, newerAt)

	// 模拟容器重启：recoverBackupStorage 毫秒级登记内存快照，不阻塞启动。
	restartBackupStorage(t, app)

	op := app.sealingOperationSnapshot("CONTROL")
	if op == nil || op.State != sealingStateQueued || op.WorkID != work.ID || op.CanDiscard {
		t.Fatalf("expected queued sealing snapshot after restart, got %+v", op)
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

	// 零点击自动归档完成后，快照清空、新点以 normal 发布且 409 准入自动解除。
	waitCondition(t, 5*time.Second, "auto-resume publish", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})

	restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := restartedStore.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pt, ok := catalog.Points[work.ID]
	if !ok {
		t.Fatalf("expected resumed point %s in catalog, got %+v", work.ID, catalog.Points)
	}
	if pt.State != "normal" || !pt.BytesKnown || pt.Bytes <= 0 {
		t.Fatalf("expected published normal point with real bytes, got %+v", pt)
	}
	if err := app.checkDeviceSealingAdmission(context.Background(), "CONTROL", false, false); err != nil {
		t.Fatalf("expected 409 admission lifted after auto-resume, got %v", err)
	}
	app.mu.RLock()
	lastBackup := app.configs["CONTROL"].LastBackup
	app.mu.RUnlock()
	if lastBackup.Before(newerAt) {
		t.Fatalf("expected LastBackup monotonically advanced to >= %v, got %v", newerAt, lastBackup)
	}
}

func TestIssue62UnconfirmedAndLegacySealingAutoResumeAsPendingOnly(t *testing.T) {
	for _, reason := range []string{backupstore.SealingReasonTransferUnconfirmed, "commit_pending"} {
		t.Run(reason, func(t *testing.T) {
			app, _, oldPoint := historyHTTPFixture(t)
			initialLast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			app.mu.Lock()
			app.configs["CONTROL"].LastBackup = initialLast
			app.mu.Unlock()

			store, err := app.backupStorage.store(oldPoint.StoreID)
			if err != nil {
				t.Fatal(err)
			}
			work := stageSealingWorkWithReason(t, store, oldPoint, "damaged-payload", reason, time.Now().UTC().Add(-time.Minute))
			restartBackupStorage(t, app)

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

			waitCondition(t, 5*time.Second, "pending auto-resume", func() bool {
				return app.sealingOperationSnapshot("CONTROL") == nil
			})

			restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := restartedStore.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			pt, ok := catalog.Points[work.ID]
			if !ok {
				t.Fatalf("expected point %s published", work.ID)
			}
			if pt.State != "pending" {
				t.Fatalf("unconfirmed (%s) must publish as pending, got %+v", reason, pt)
			}
			app.mu.RLock()
			gotLast := app.configs["CONTROL"].LastBackup
			app.mu.RUnlock()
			if !gotLast.Equal(initialLast) {
				t.Fatalf("unconfirmed (%s) must not advance LastBackup: got %v want %v", reason, gotLast, initialLast)
			}
		})
	}
}

func TestIssue62PauseResumeAndRestartAutoResumeLifecycle(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "pausable-payload", backupstore.SealingReasonTransferConfirmed, time.Now().UTC().Add(-time.Minute))
	restartBackupStorage(t, app)

	// 占住 m.slot 确定性卡住后台整理在 running(preparing) 阶段。
	app.backupStorage.slot <- struct{}{}
	slotHeld := true
	releaseSlot := func() {
		if slotHeld {
			<-app.backupStorage.slot
			slotHeld = false
		}
	}
	defer releaseSlot()

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		releaseSlot()
		cancelLoop()
		<-loopDone
	})

	waitCondition(t, 5*time.Second, "sealing running", func() bool {
		op := app.sealingOperationSnapshot("CONTROL")
		return op != nil && op.State == sealingStateRunning
	})

	// 1. 活跃封存期间：GET /api/backup-history/{udid}、GET /api/status、准入检查与调度器必须零阻塞返回。
	histRec := historyRequest(t, app, h, http.MethodGet, "/api/backup-history/CONTROL", nil)
	if histRec.Code != http.StatusOK {
		t.Fatalf("GET history during sealing = %d: %s", histRec.Code, histRec.Body.String())
	}
	var histBody map[string]any
	if err := json.Unmarshal(histRec.Body.Bytes(), &histBody); err != nil {
		t.Fatal(err)
	}
	if histBody["can_pause_sealing"] != true {
		t.Fatalf("expected can_pause_sealing=true, got %+v", histBody)
	}
	if _, hasDiscard := histBody["discardable_work_id"]; hasDiscard {
		t.Fatalf("running state must NOT expose discardable_work_id: %+v", histBody)
	}
	if err := app.checkDeviceSealingAdmission(context.Background(), "CONTROL", false, false); err == nil {
		t.Fatal("expected immediate 409 admission error during active sealing")
	}
	if app.schedulerSealingReady("CONTROL") {
		t.Fatal("expected schedulerSealingReady=false during active sealing")
	}

	// 2. 发起暂停：应取消 sealCtx、不设置 AutoBackupHold，且不暴露清理入口、不被 loop 自动重启。
	pauseRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/sealing-pause", map[string]any{})
	if pauseRec.Code != http.StatusAccepted {
		t.Fatalf("POST sealing-pause = %d: %s", pauseRec.Code, pauseRec.Body.String())
	}

	waitCondition(t, 5*time.Second, "sealing paused", func() bool {
		op := app.sealingOperationSnapshot("CONTROL")
		return op != nil && op.State == sealingStatePaused && op.CanRetry && !op.CanDiscard
	})
	releaseSlot()

	// 暂停态下即使唤醒 loop 也不得自动抢跑，且拒绝非法 DELETE 清理。
	app.sealingController().wake()
	time.Sleep(80 * time.Millisecond)
	if op := app.sealingOperationSnapshot("CONTROL"); op == nil || op.State != sealingStatePaused {
		t.Fatalf("paused sealing should stay paused, got %+v", op)
	}
	app.mu.RLock()
	held := app.backupHoldUnsafe("CONTROL").Held
	app.mu.RUnlock()
	if held {
		t.Fatal("pausing sealing must not set AutoBackupHold")
	}

	delRec := historyRequest(t, app, h, http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, map[string]any{"confirm": work.ID})
	if delRec.Code != http.StatusConflict {
		t.Fatalf("DELETE sealing in paused state must return 409, got %d: %s", delRec.Code, delRec.Body.String())
	}

	// 3. 验证暂停仅在内存生效：重启后自动恢复队列并零点击完成归档。
	cancelLoop()
	<-loopDone
	restartBackupStorage(t, app)
	if op := app.sealingOperationSnapshot("CONTROL"); op == nil || op.State != sealingStateQueued {
		t.Fatalf("restart after pause must restore queued auto-resume, got %+v", op)
	}

	loopCtx2, cancelLoop2 := context.WithCancel(context.Background())
	loopDone2 := make(chan struct{})
	go func() {
		defer close(loopDone2)
		app.historySealingResumeLoop(loopCtx2)
	}()
	t.Cleanup(func() {
		cancelLoop2()
		<-loopDone2
	})
	waitCondition(t, 5*time.Second, "auto-resume after restart from pause", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})
}

func TestIssue62ForegroundBackupStopDuringSealingPausesWithoutAutoHold(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "fg-sealing-payload", backupstore.SealingReasonTransferConfirmed, time.Now().UTC().Add(-time.Minute))
	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}

	// 占住 m.slot 让前台 runForegroundHistorySealing 停在可取消等待阶段。
	app.backupStorage.slot <- struct{}{}
	defer func() { <-app.backupStorage.slot }()

	job := &backupJob{
		id:              "bkp-abcdef123456",
		udid:            "CONTROL",
		commandFinished: true,
		resultSet:       true,
	}
	app.mu.Lock()
	app.backupJobs["CONTROL"] = job
	app.backupInProgress["CONTROL"] = true
	app.mu.Unlock()
	t.Cleanup(func() {
		app.mu.Lock()
		delete(app.backupJobs, "CONTROL")
		delete(app.backupInProgress, "CONTROL")
		app.mu.Unlock()
	})

	run := &backupHistoryRun{active: true, store: store, state: st, work: work, generation: oldPoint.Generation}
	check := &backupCheckResult{Kind: "quick", State: "passed", CompletedAt: time.Now().UTC()}
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		app.runForegroundHistorySealing(job, run, check, time.Now().UTC())
	}()

	waitCondition(t, 5*time.Second, "foreground sealing running", func() bool {
		op := app.sealingOperationSnapshot("CONTROL")
		return op != nil && op.State == sealingStateRunning
	})

	// 通过既有 /api/backup-stop/{udid} 停止处于封存阶段的前台任务：不得写入 AutoBackupHold，且干净转为 paused。
	stopRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-stop/CONTROL", map[string]any{"job_id": job.id})
	if stopRec.Code != http.StatusAccepted && stopRec.Code != http.StatusOK {
		t.Fatalf("POST /api/backup-stop during sealing = %d: %s", stopRec.Code, stopRec.Body.String())
	}

	select {
	case <-fgDone:
	case <-time.After(5 * time.Second):
		t.Fatal("foreground sealing did not exit after /api/backup-stop")
	}

	op := app.sealingOperationSnapshot("CONTROL")
	if op == nil || op.State != sealingStatePaused || op.WorkID != work.ID || !op.CanRetry || op.CanDiscard {
		t.Fatalf("expected paused sealing after foreground stop, got %+v", op)
	}
	app.mu.RLock()
	held := app.backupHoldUnsafe("CONTROL").Held
	app.mu.RUnlock()
	if held {
		t.Fatal("stopping post-transfer sealing must not set AutoBackupHold")
	}
}

func TestIssue62DataSuspectRejectsRetryAndAllowsDiscard(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "corrupt-writeback", backupstore.SealingReasonSyncWritebackFailed, time.Now().UTC().Add(-time.Minute))
	restartBackupStorage(t, app)

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
		app.sealingWorkers.Wait()
	})

	// 重启后直接显示 data_suspect，且自动循环绝不发布它。
	time.Sleep(80 * time.Millisecond)
	op := app.sealingOperationSnapshot("CONTROL")
	if op == nil || op.State != sealingStateDataSuspect || op.CanRetry || !op.CanDiscard || op.ErrorCode != i18n.HistorySealingWritebackFailed {
		t.Fatalf("unexpected data_suspect snapshot: %+v", op)
	}

	// 方案 B：禁止重试 data_suspect。
	retryRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/sealing-retry", map[string]any{})
	if retryRec.Code != http.StatusConflict {
		t.Fatalf("POST sealing-retry on data_suspect must return 409, got %d: %s", retryRec.Code, retryRec.Body.String())
	}

	// 缺少 CSRF 头必须返回 403。
	noCSRF := httptest.NewRequest(http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, strings.NewReader(`{"confirm":"`+work.ID+`"}`))
	noCSRFRec := httptest.NewRecorder()
	h.ServeHTTP(noCSRFRec, noCSRF)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("DELETE without CSRF must return 403, got %d", noCSRFRec.Code)
	}

	// 确认码错误必须返回 400。
	badRec := historyRequest(t, app, h, http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, map[string]any{"confirm": "wrong"})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE with wrong confirm must return 400, got %d", badRec.Code)
	}

	// 合法二次确认后返回 202，异步清理完成并解除 409 门禁。
	okRec := historyRequest(t, app, h, http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, map[string]any{"confirm": work.ID})
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("DELETE data_suspect = %d: %s", okRec.Code, okRec.Body.String())
	}

	waitCondition(t, 5*time.Second, "data_suspect discarded", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})
	app.sealingWorkers.Wait()
	if err := app.checkDeviceSealingAdmission(context.Background(), "CONTROL", false, false); err != nil {
		t.Fatalf("admission still blocked after discard: %v", err)
	}
}

func TestIssue62PersistentFailureStopsSpinAllowsRetryOrDiscard(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "blocked-payload", backupstore.SealingReasonTransferConfirmed, time.Now().UTC().Add(-time.Minute))

	// 在 work/<id>/<udid> 内植入硬链接（Nlink=2）制造稳定的 ErrUnsafe 失败，避免 chmod 对 root 失效。
	outside := filepath.Join(t.TempDir(), "hardlink-outside")
	if err := os.Link(filepath.Join(work.Directory, "Info.plist"), outside); err != nil {
		t.Fatal(err)
	}
	restartBackupStorage(t, app)

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
		app.sealingWorkers.Wait()
	})

	waitCondition(t, 5*time.Second, "sealing enters failed state", func() bool {
		op := app.sealingOperationSnapshot("CONTROL")
		return op != nil && op.State == sealingStateFailed && op.CanRetry && op.CanDiscard
	})

	// 历史接口在 failed 态暴露 can_retry_sealing 与 discardable_work_id。
	histRec := historyRequest(t, app, h, http.MethodGet, "/api/backup-history/CONTROL", nil)
	var histBody map[string]any
	if err := json.Unmarshal(histRec.Body.Bytes(), &histBody); err != nil {
		t.Fatal(err)
	}
	if histBody["can_retry_sealing"] != true || histBody["discardable_work_id"] != work.ID {
		t.Fatalf("expected retry + discardable_work_id in failed state, got %+v", histBody)
	}

	// 修复根因（移除外部硬链接）后点击重试整理：成功发布并解锁。
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	retryRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/sealing-retry", map[string]any{})
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("POST sealing-retry = %d: %s", retryRec.Code, retryRec.Body.String())
	}
	waitCondition(t, 5*time.Second, "sealing succeeds after retry", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})
}

func TestIssue62RetryRecoversUncertainStoreAfterTailFailureAndPublishesNormal(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	app.sealingBusyRetryDelay = 30 * time.Millisecond
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	storePath, ok := app.backupStorage.storePath(oldPoint.StoreID)
	if !ok {
		t.Fatal("missing store path")
	}
	newerAt := time.Now().UTC().Add(-time.Minute)
	work := stageSealingWorkWithReason(t, store, oldPoint, "tail-uncertain-payload", backupstore.SealingReasonTransferConfirmed, newerAt)

	// 在尾部故障发生前即已持有一条只读租约（模拟导出会话进行中），用于验证 Recover=ErrBusy 时不会清掉界面快照。
	lease, err := store.Acquire(oldPoint.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	// 制造残留损坏 descriptor，触发 ResumeCommit 将 Store 标记为 ErrUncertain（模拟 descriptor 尾部失败）。
	descFile := filepath.Join(storePath, "descriptors", work.ID+".json")
	if err := os.WriteFile(descFile, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResumeCommit(context.Background(), work.ID, backupstore.ResumePatch{
		Generation: oldPoint.Generation,
		State:      "normal",
		Check:      oldPoint.Check,
	}, backupstore.CommitOptions{}); !errors.Is(err, backupstore.ErrUncertain) {
		t.Fatalf("expected ErrUncertain from corrupt descriptor, got %v", err)
	}
	// 清理损坏 descriptor 模拟瞬时故障恢复，同时保留内存 failed 快照与 Store.uncertain 状态。
	if err := os.Remove(descFile); err != nil {
		t.Fatal(err)
	}
	app.handleSealingFailure("CONTROL", oldPoint.StoreID, work.ID, oldPoint.EpochID, "tail-att", backupstore.ErrUncertain, nil)

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		app.historySealingResumeLoop(loopCtx)
	}()
	t.Cleanup(func() {
		cancelLoop()
		<-loopDone
		app.sealingWorkers.Wait()
	})

	retryRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/sealing-retry", map[string]any{})
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("POST sealing-retry = %d: %s", retryRec.Code, retryRec.Body.String())
	}
	time.Sleep(100 * time.Millisecond)
	if op := app.sealingOperationSnapshot("CONTROL"); op == nil || op.WorkID != work.ID {
		t.Fatalf("sealing task vanished while Recover was ErrBusy: %+v", op)
	}

	// 释放读租约：后台循环自动 Recover 不确定库、保留 transfer_confirmed 并发布为 normal。
	lease.Close()
	waitCondition(t, 5*time.Second, "uncertain store recovered and point published", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})
	snap, err := store.ReadSnapshot()
	if err != nil {
		t.Fatalf("store still unavailable after recovery: %v", err)
	}
	published, ok := snap.Points[work.ID]
	if !ok || published.State != "normal" {
		t.Fatalf("expected published normal point %s, got ok=%v %+v", work.ID, ok, published)
	}
}

func TestIssue62DiscardRetriesCleanlyAfterDowngradeFailureInSameProcess(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "discard-retry-payload", backupstore.SealingReasonSyncWritebackFailed, time.Now().UTC().Add(-time.Minute))

	// 构造超过 132 层的深目录，使 DiscardSealingWork 在完成 Step 2 降级（phase=work, ExplicitDelete=true）后于 Step 3 失败。
	deepRoot := filepath.Join(work.Directory, "deep-fail")
	cur := deepRoot
	for i := 0; i < 136; i++ {
		cur = filepath.Join(cur, "d")
	}
	if err := os.MkdirAll(cur, 0700); err != nil {
		t.Fatal(err)
	}

	app.handleSealingFailure("CONTROL", oldPoint.StoreID, work.ID, oldPoint.EpochID, "disc-att", backupstore.ErrSyncWriteback, nil)

	// 第一次丢弃：降级落盘后在 Step 3 失败并回退回 data_suspect。
	firstRec := historyRequest(t, app, h, http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, map[string]any{"confirm": work.ID})
	if firstRec.Code != http.StatusAccepted {
		t.Fatalf("first DELETE = %d: %s", firstRec.Code, firstRec.Body.String())
	}
	waitCondition(t, 5*time.Second, "first discard fails back to data_suspect", func() bool {
		op := app.sealingOperationSnapshot("CONTROL")
		return op != nil && op.State == sealingStateDataSuspect && op.CanDiscard
	})
	app.sealingWorkers.Wait()

	// 移除深目录根因后同进程第二次丢弃：必须恢复不确定库并幂等完成清理。
	if err := os.RemoveAll(deepRoot); err != nil {
		t.Fatal(err)
	}
	secondRec := historyRequest(t, app, h, http.MethodDelete, "/api/backup-history/CONTROL/sealing/"+work.ID, map[string]any{"confirm": work.ID})
	if secondRec.Code != http.StatusAccepted {
		t.Fatalf("second DELETE = %d: %s", secondRec.Code, secondRec.Body.String())
	}
	waitCondition(t, 5*time.Second, "second discard succeeds", func() bool {
		return app.sealingOperationSnapshot("CONTROL") == nil
	})
	app.sealingWorkers.Wait()
	if err := app.checkDeviceSealingAdmission(context.Background(), "CONTROL", false, false); err != nil {
		t.Fatalf("admission still blocked after second discard: %v", err)
	}
}

func TestIssue62SealingGatesEncryptionLocalDeleteAndResolvesPreexistingPendingOnResume(t *testing.T) {
	app, h, oldPoint := historyHTTPFixture(t)
	aesStore, err := newAESSecretStore(testKey32(), tempSecretsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = aesStore
	app.backupGenerations = nil
	app.mu.Lock()
	app.devices["CONTROL"] = &device{UDID: "CONTROL", Name: "Control Phone", IsOnline: true, Connection: "usb"}
	app.mu.Unlock()

	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "gated-payload", backupstore.SealingReasonTransferConfirmed, time.Now().UTC().Add(-time.Minute))
	app.handleSealingFailure("CONTROL", oldPoint.StoreID, work.ID, oldPoint.EpochID, "gate-att", context.Canceled, nil)

	// 待封存/暂停态下，改密、开加密、本地删除均应返回待封存冲突。
	if err := app.ChangeBackupPassword(context.Background(), "CONTROL", "old", "new"); err == nil {
		t.Fatal("ChangeBackupPassword must be blocked while sealing is pending")
	} else if status, code, ok := historyAdmissionHTTPStatus(err); !ok || status != http.StatusConflict || code != "history_pending_work" {
		t.Fatalf("unexpected ChangeBackupPassword error: %v", err)
	}
	if err := app.SetBackupEncryption(context.Background(), "CONTROL", true, "pw"); err == nil {
		t.Fatal("SetBackupEncryption must be blocked while sealing is pending")
	}
	if _, _, err := app.acquireLocalBackupOp("CONTROL", true); err == nil {
		t.Fatal("mutating acquireLocalBackupOp must be blocked while sealing is pending")
	}
	encRec := historyRequest(t, app, h, http.MethodPost, "/api/encryption/CONTROL", map[string]any{"enable": true, "password": "pw"})
	if encRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/encryption while sealing pending = %d, want 409: %s", encRec.Code, encRec.Body.String())
	}
	chgRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-changepw/CONTROL", map[string]any{"old": "old", "new": "new"})
	if chgRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/backup-changepw while sealing pending = %d, want 409: %s", chgRec.Code, chgRec.Body.String())
	}

	// sealingInProgress 持独占期间，acquireDeviceOp 与只读 acquireLocalBackupOp 均必须返回 Busy。
	app.mu.Lock()
	if app.sealingInProgress == nil {
		app.sealingInProgress = map[string]bool{}
	}
	app.sealingInProgress["CONTROL"] = true
	app.mu.Unlock()
	if _, _, _, err := app.acquireDeviceOp("CONTROL"); err == nil {
		t.Fatal("acquireDeviceOp must reject while sealingInProgress is active")
	}
	if _, _, err := app.acquireLocalBackupOp("CONTROL", false); err == nil {
		t.Fatal("acquireLocalBackupOp must reject while sealingInProgress is active")
	}
	app.mu.Lock()
	delete(app.sealingInProgress, "CONTROL")
	app.mu.Unlock()

	// 回归测试：若备份开始前已存在历史未决 Pending，暂停后再走后台续做必须与前台封存行为一致，
	// 归档 Pending 并锚定新 Current，绝不能捏造未登记的幽灵代际永久卡死增量基线。
	reg := app.generationRegistry()
	if _, err := reg.begin("CONTROL", "enable", "", "brand-new-secret"); err != nil {
		t.Fatalf("generations.begin: %v", err)
	}
	retryRec := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/sealing-retry", map[string]any{"work_id": work.ID})
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("POST sealing-retry = %d: %s", retryRec.Code, retryRec.Body.String())
	}
	app.runSealingResumePass(context.Background())

	snap, err := store.ReadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	published, ok := snap.Points[work.ID]
	if !ok || published.State != "normal" {
		t.Fatalf("expected resumed point %s published as normal, got ok=%v %+v", work.ID, ok, published)
	}
	genState, err := reg.load("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if genState.Pending != nil {
		t.Fatalf("expected preexisting Pending cleared after resumed sealing, got %+v", genState.Pending)
	}
	if genState.Current != published.Generation.ID {
		t.Fatalf("generation Current = %s, want published point generation %s", genState.Current, published.Generation.ID)
	}
	if _, registered := genState.Generations[published.Generation.ID]; !registered {
		t.Fatalf("published generation %s missing from generation registry", published.Generation.ID)
	}
}

func TestIssue62StopBackupDuringPublishingReturnsConflictWithoutHold(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	jobID := "fg-publishing-job"
	app.mu.Lock()
	if app.backupJobs == nil {
		app.backupJobs = map[string]*backupJob{}
	}
	app.backupJobs["CONTROL"] = &backupJob{
		id:              jobID,
		udid:            "CONTROL",
		commandFinished: true,
	}
	app.mu.Unlock()

	c := app.sealingController()
	c.mu.Lock()
	st := c.deviceUnsafe("CONTROL")
	st.foregroundActive = true
	st.foregroundJobID = jobID
	st.op = historySealingOperation{
		AttemptID: "pub-att",
		StoreID:   oldPoint.StoreID,
		WorkID:    "a" + strings.Repeat("0", 31),
		EpochID:   oldPoint.EpochID,
		State:     sealingStateRunning,
		Phase:     "publishing",
		CanPause:  false,
	}
	c.mu.Unlock()

	if err := app.stopBackup("CONTROL", jobID); !errors.Is(err, backupstore.ErrConflict) {
		t.Fatalf("stopBackup during publishing must return ErrConflict, got %v", err)
	}
	app.mu.RLock()
	held := app.backupHoldUnsafe("CONTROL").Held
	app.mu.RUnlock()
	if held {
		t.Fatal("stopBackup during publishing must not set AutoBackupHold")
	}
}

func TestIssue62InMemoryPreservedWorkRetriesAndPrunesWithoutDiskSidecar(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work, err := store.NewWork("in-memory-stage-job")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	writeHistoryBackup(t, work.Directory, "finished", "in-memory-preserved")
	now := time.Now().UTC().Add(-time.Minute)
	staged := backupstore.Point{
		ID:          work.ID,
		StoreID:     oldPoint.StoreID,
		UDID:        "CONTROL",
		Generation:  oldPoint.Generation,
		EpochID:     oldPoint.EpochID,
		JobID:       "in-memory-stage-job",
		CompletedAt: now,
		Day:         now.In(app.deploymentLocation()).Format("2006-01-02"),
		Timezone:    app.deploymentLocation().String(),
		State:       "pending",
		Check:       backupstore.Check{State: "unavailable", Scope: "quick", Reason: backupstore.SealingReasonTransferConfirmed, CheckedAt: now},
	}
	app.backupStorage.markPreservedWorkRecord(preservedWorkRecord{
		UDID:              "CONTROL",
		StoreID:           oldPoint.StoreID,
		WorkID:            work.ID,
		Point:             staged,
		TransferConfirmed: true,
	})
	sidecar := filepath.Join(app.paths.ConfigsRoot, "history-preserved-work.json")
	if _, err := os.Stat(sidecar); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-memory preserved work must not create disk sidecar %s, got %v", sidecar, err)
	}

	// 同进程内后台续做应自动补做 StageSealing 并发布为 normal，且完成后自动清理内存保护记录。
	app.runSealingResumePass(context.Background())
	snap, err := store.ReadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if pt, ok := snap.Points[work.ID]; !ok || pt.State != "normal" {
		t.Fatalf("expected published normal point %s, got ok=%v %+v", work.ID, ok, pt)
	}
	if app.backupStorage.isPreservedWork(oldPoint.StoreID, work.ID) {
		t.Fatal("in-memory preserved work was not cleared after publish")
	}
	if err := app.checkDeviceSealingAdmission(context.Background(), "CONTROL", false, false); err != nil {
		t.Fatalf("admission still blocked after publish: %v", err)
	}
}

func TestIssue62LegacyBytesKnownAndSyncStartedAutoResumeAsPending(t *testing.T) {
	t.Run("legacy v1.6.0 BytesKnown=true sealing auto-resumes as pending", func(t *testing.T) {
		app, _, oldPoint := historyHTTPFixture(t)
		store, err := app.backupStorage.store(oldPoint.StoreID)
		if err != nil {
			t.Fatal(err)
		}
		work, err := store.NewWork("legacy-v160-job")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(work.Directory, 0700); err != nil {
			t.Fatal(err)
		}
		writeHistoryBackup(t, work.Directory, "finished", "legacy-v160-payload")
		beforeLastBackup := time.Now().UTC().Add(-2 * time.Minute)
		app.mu.Lock()
		app.configs["CONTROL"].LastBackup = beforeLastBackup
		app.mu.Unlock()
		now := time.Now().UTC().Add(-time.Minute)
		// 直接落盘 v1.6.0/PR 1 格式（BytesKnown=true, Reason=""）的 sealing 事务。
		legacyPoint := backupstore.Point{
			ID:          work.ID,
			StoreID:     oldPoint.StoreID,
			UDID:        "CONTROL",
			Generation:  oldPoint.Generation,
			EpochID:     oldPoint.EpochID,
			JobID:       "legacy-v160-job",
			CompletedAt: now,
			CommittedAt: now,
			Day:         now.In(app.deploymentLocation()).Format("2006-01-02"),
			Timezone:    app.deploymentLocation().String(),
			State:       "normal",
			Bytes:       1234,
			BytesKnown:  true,
			Check:       backupstore.Check{State: "passed", Scope: "quick", CheckedAt: now},
		}
		confirmed, suspect := sealingTransferConfidence(legacyPoint)
		if confirmed || suspect {
			t.Fatalf("legacy BytesKnown=true sealing must be resumable as pending, got confirmed=%v suspect=%v", confirmed, suspect)
		}
		storePath, ok := app.backupStorage.storePath(oldPoint.StoreID)
		if !ok {
			t.Fatal("storePath missing")
		}
		txPayload, err := json.Marshal(map[string]any{
			"schema":   1,
			"id":       work.ID,
			"store_id": oldPoint.StoreID,
			"job_id":   "legacy-v160-job",
			"phase":    "sealing",
			"point":    legacyPoint,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storePath, "transactions", work.ID+".json"), txPayload, 0600); err != nil {
			t.Fatal(err)
		}

		app.runSealingResumePass(context.Background())
		snap, err := store.ReadSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		pt, ok := snap.Points[work.ID]
		if !ok || pt.State != "pending" {
			t.Fatalf("expected legacy sealing published as pending, got ok=%v %+v", ok, pt)
		}
		if !app.configs["CONTROL"].LastBackup.Equal(beforeLastBackup) {
			t.Fatalf("pending legacy resume must not advance LastBackup: before=%v after=%v", beforeLastBackup, app.configs["CONTROL"].LastBackup)
		}
	})

	t.Run("hard crash sync_started sealing auto-resumes as pending without data_suspect", func(t *testing.T) {
		app, _, oldPoint := historyHTTPFixture(t)
		store, err := app.backupStorage.store(oldPoint.StoreID)
		if err != nil {
			t.Fatal(err)
		}
		beforeLastBackup := time.Now().UTC().Add(-2 * time.Minute)
		app.mu.Lock()
		app.configs["CONTROL"].LastBackup = beforeLastBackup
		app.mu.Unlock()
		work := stageSealingWorkWithReason(t, store, oldPoint, "crash-sync-started-payload", backupstore.SealingReasonSyncStarted, time.Now().UTC().Add(-time.Minute))
		app.runSealingResumePass(context.Background())

		snap, err := store.ReadSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		pt, ok := snap.Points[work.ID]
		if !ok || pt.State != "pending" {
			t.Fatalf("expected sync_started hard-crash sealing auto-resumed as pending, got ok=%v %+v", ok, pt)
		}
		if op := app.sealingOperationSnapshot("CONTROL"); op != nil {
			t.Fatalf("expected sealing snapshot cleared after pending publish, got %+v", op)
		}
		if !app.configs["CONTROL"].LastBackup.Equal(beforeLastBackup) {
			t.Fatalf("pending sync_started resume must not advance LastBackup: before=%v after=%v", beforeLastBackup, app.configs["CONTROL"].LastBackup)
		}
	})
}

func TestIssue62PendingDiscardFailureReportsFailedInsteadOfDataSuspect(t *testing.T) {
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stageSealingWorkWithReason(t, store, oldPoint, "discard-fail-msg", backupstore.SealingReasonSyncWritebackFailed, time.Now().UTC().Add(-time.Minute))
	// 制造超深目录使 DiscardSealingWork 降级为 ExplicitDelete 后在 Step 3 失败。
	deepRoot := filepath.Join(work.Directory, "deep-fail")
	cur := deepRoot
	for i := 0; i < 136; i++ {
		cur = filepath.Join(cur, "d")
	}
	if err := os.MkdirAll(cur, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(deepRoot) })
	if err := store.DiscardSealingWork(context.Background(), work.ID); err == nil {
		t.Fatal("expected deep dir discard failure")
	}
	if _, err := store.Recover(context.Background()); err != nil {
		t.Fatalf("store.Recover: %v", err)
	}

	app.finishPendingDiscardsForDevice(context.Background(), app.backupStorage, "CONTROL", []pendingDiscardRecord{{StoreID: oldPoint.StoreID, WorkID: work.ID}})
	op := app.sealingOperationSnapshot("CONTROL")
	if op == nil || op.State != sealingStateFailed || !op.CanDiscard || op.CanRetry {
		t.Fatalf("pending discard failure must surface failed(canDiscard=true, canRetry=false), got %+v", op)
	}
}
