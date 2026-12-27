package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/i18n"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureStdLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

func stagePendingSealingWork(t *testing.T, app *application, udid string, store *backupstore.Store, basePoint backupstore.Point, payload string) backupstore.Work {
	t.Helper()
	work, err := store.NewWork("sealing-fixture")
	if err != nil {
		t.Fatalf("NewWork: %v", err)
	}
	writeHistoryBackup(t, work.Directory, "finished", payload)
	staged := basePoint
	staged.ID = ""
	staged.State = "pending"
	staged.Bytes = 0
	staged.BytesKnown = false
	staged.CompletedAt = time.Now().UTC()
	staged.Check = backupstore.Check{
		State:     "unavailable",
		Scope:     "quick",
		Reason:    "commit_pending",
		CheckedAt: staged.CompletedAt,
	}
	if err := store.StageSealing(work.ID, staged); err != nil {
		t.Fatalf("StageSealing: %v", err)
	}
	return work
}

func restartBackupStorage(t *testing.T, app *application) {
	t.Helper()
	app.closeBackupIndex()
	if err := app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.backupStorage = nil
	app.mu.Unlock()
	if err := app.recoverBackupStorage(context.Background()); err != nil {
		t.Fatalf("recoverBackupStorage after restart: %v", err)
	}
}

func TestIssue62RestartPreservesSealingWork(t *testing.T) {
	logs := captureStdLogs(t)
	app, _, oldPoint := historyHTTPFixture(t)
	store, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	work := stagePendingSealingWork(t, app, "CONTROL", store, oldPoint, "large-sealing-payload")

	// 模拟 Issue #62：封存中途重启，触发 recoverBackupStorage -> reclaimHistoryWork。
	logs.Reset()
	restartBackupStorage(t, app)

	if !strings.Contains(logs.String(), "event=backup.history_sealing_work_preserved") {
		t.Fatalf("expected event=backup.history_sealing_work_preserved log on startup, got: %s", logs.String())
	}

	restartedStore, err := app.backupStorage.store(oldPoint.StoreID)
	if err != nil {
		t.Fatalf("store after restart: %v", err)
	}
	sealing, err := restartedStore.SealingWork()
	if err != nil {
		t.Fatalf("SealingWork after restart: %v", err)
	}
	if len(sealing) != 1 || sealing[0].ID != work.ID {
		t.Fatalf("sealing work lost after restart: %+v", sealing)
	}
	if data, err := os.ReadFile(filepath.Join(work.Directory, "payload")); err != nil || string(data) != "large-sealing-payload" {
		t.Fatalf("sealing payload lost after restart: %v %q", err, string(data))
	}
	if err := restartedStore.AbortWork(context.Background(), work.ID); !errors.Is(err, backupstore.ErrConflict) {
		t.Fatalf("AbortWork on sealing after restart = %v, want ErrConflict", err)
	}

	// 旧历史点仍完整可读。
	lease, err := restartedStore.Acquire(oldPoint.ID)
	if err != nil {
		t.Fatalf("old point unreadable after restart: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(lease.Directory, "payload"))
	_ = lease.Close()
	if err != nil || string(data) != "export me" {
		t.Fatalf("old point payload damaged: %v %q", err, string(data))
	}

	// 即使 locations.Devices 缺少该设备条目（仅存在于 locations.Stores），启动日志仍须覆盖并保留。
	logs.Reset()
	app.backupStorage.mu.Lock()
	delete(app.backupStorage.locations.Devices, "CONTROL")
	if err := app.backupStorage.save(); err != nil {
		app.backupStorage.mu.Unlock()
		t.Fatal(err)
	}
	app.backupStorage.mu.Unlock()
	restartBackupStorage(t, app)
	if !strings.Contains(logs.String(), "event=backup.history_sealing_work_preserved") {
		t.Fatalf("expected sealing preservation log for store-only device entry, got: %s", logs.String())
	}
}

func TestHistoryStageSealingSurvivesGenerationFailureAndRestart(t *testing.T) {
	app := historyTestApp(t)
	var seenWorkParent string
	historyCommand(t, app, "finished", "generation-fail-payload", 0, &seenWorkParent)

	// 在设备传输完成后、finishBackupHistory 写代际前制造落盘错误，验证 StageSealing 已提前落盘保护副本。
	origCmd := app.backupCommand
	app.backupCommand = func(ctx context.Context, name string, args ...string) *execCmd {
		cmd := origCmd(ctx, name, args...)
		app.generationRegistry().write = func(string, []byte, os.FileMode) error { return syscall.EROFS }
		return cmd
	}

	if err := app.PerformBackup("CONTROL"); err != nil {
		t.Fatalf("PerformBackup returned error after device transfer succeeded: %v", err)
	}
	app.generationRegistry().write = nil

	if seenWorkParent == "" {
		t.Fatal("backup command did not run")
	}
	workID := filepath.Base(seenWorkParent)
	if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "generation-fail-payload" {
		t.Fatalf("work payload was deleted on generation failure: %v %q", err, string(data))
	}

	// 模拟重启恢复，副本仍应作为 sealing 被保留。
	restartBackupStorage(t, app)
	stores, err := app.backupStorage.deviceStores("CONTROL")
	if err != nil || len(stores) != 1 {
		t.Fatalf("deviceStores = %d, %v", len(stores), err)
	}
	sealing, err := stores[0].SealingWork()
	if err != nil {
		t.Fatalf("SealingWork: %v", err)
	}
	if len(sealing) != 1 || sealing[0].ID != workID {
		t.Fatalf("expected sealing work %s after restart, got %+v", workID, sealing)
	}
	if err := stores[0].AbortWork(context.Background(), workID); !errors.Is(err, backupstore.ErrConflict) {
		t.Fatalf("AbortWork on preserved sealing work = %v, want ErrConflict", err)
	}
	if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "generation-fail-payload" {
		t.Fatalf("payload missing after restart: %v %q", err, string(data))
	}
}

func TestBackupCommandOutcomeLateCancelAndStdoutTruncationPreserveSealing(t *testing.T) {
	t.Run("late cancel racing with exit 0 and Backup Successful commits", func(t *testing.T) {
		app := historyTestApp(t)
		app.hub = newEventHub()
		updates := app.hub.Subscribe()
		defer app.hub.Unsubscribe(updates)

		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "late-cancel-payload")
			return newExecCmd(ctx, "/bin/sh", "-c", `trap 'printf "Backup Successful.\n"; exit 0' INT
printf 'IOSBK_ACTIVITY 1 receiving\n' >&2
while :; do sleep 0.05; done`)
		}

		job, err := app.beginBackupJob("CONTROL", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- app.runBackupJob(job) }()
		t.Cleanup(func() { job.cancel(context.Canceled) })

		deadline := time.After(5 * time.Second)
		for {
			select {
			case raw := <-updates:
				var snap statusSnapshot
				if err := json.Unmarshal(raw, &snap); err != nil {
					t.Fatal(err)
				}
				if len(snap.Devices) > 0 && snap.Devices[0].BackupProgress != nil && snap.Devices[0].BackupProgress.Phase == "receiving" {
					goto stopNow
				}
			case <-deadline:
				t.Fatal("backup tool did not enter receiving phase")
			}
		}
	stopNow:
		if err := app.stopBackup("CONTROL", job.id); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("exit 0 + Backup Successful must not be overwritten by late cancel, got %v", err)
			}
		case <-deadline:
			t.Fatal("backup job did not finish")
		}

		points := historyPoints(t, app)
		if len(points) != 1 {
			t.Fatalf("expected committed history point, got %d", len(points))
		}
	})

	t.Run("exit 0 with truncated stdout preserves work as sealing without false success", func(t *testing.T) {
		app := historyTestApp(t)
		var seenWorkParent string
		longLine := strings.Repeat("x", maxBackupLogLineBytes+4096)
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			seenWorkParent = dest
			writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "truncated-stdout-payload")
			// 单行超限且不打印 Backup Successful.，触发 STDOUT damaged 且进程退出码为 0。
			return newExecCmd(ctx, "/bin/sh", "-c", "printf '%s\\n' \"$1\"", "sh", longLine)
		}

		err := app.PerformBackup("CONTROL")
		if err == nil {
			t.Fatal("expected error when Backup Successful. was not observed")
		}
		if !app.configs["CONTROL"].LastBackup.IsZero() {
			t.Fatalf("LastBackup must not be updated on unconfirmed backup, got %v", app.configs["CONTROL"].LastBackup)
		}
		if seenWorkParent == "" {
			t.Fatal("backup command did not run")
		}
		workID := filepath.Base(seenWorkParent)

		// 重启后仍应以 sealing 保留，不被回收误删。
		restartBackupStorage(t, app)
		stores, err := app.backupStorage.deviceStores("CONTROL")
		if err != nil || len(stores) != 1 {
			t.Fatalf("deviceStores = %d, %v", len(stores), err)
		}
		sealing, err := stores[0].SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].ID != workID {
			t.Fatalf("expected sealing work %s preserved, got %+v (%v)", workID, sealing, err)
		}
		if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "truncated-stdout-payload" {
			t.Fatalf("payload damaged: %v %q", err, string(data))
		}
	})

	t.Run("exit 0 with child holding stdout triggers ErrWaitDelay and preserves sealing", func(t *testing.T) {
		app := historyTestApp(t)
		var seenWorkParent string
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			seenWorkParent = dest
			writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "waitdelay-payload")
			// 子进程继承 stdout 但关闭 fd 3（工作目录锁），主进程以 0 退出后触发 os/exec WaitDelay。
			return newExecCmd(ctx, "/bin/sh", "-c", "sleep 4 3>&- & exit 0")
		}

		err := app.PerformBackup("CONTROL")
		if err == nil {
			t.Fatal("expected error on WaitDelay without completion line")
		}
		if !app.configs["CONTROL"].LastBackup.IsZero() {
			t.Fatalf("LastBackup must not be updated on WaitDelay, got %v", app.configs["CONTROL"].LastBackup)
		}
		if seenWorkParent == "" {
			t.Fatal("backup command did not run")
		}
		workID := filepath.Base(seenWorkParent)

		restartBackupStorage(t, app)
		stores, err := app.backupStorage.deviceStores("CONTROL")
		if err != nil || len(stores) != 1 {
			t.Fatalf("deviceStores = %d, %v", len(stores), err)
		}
		sealing, err := stores[0].SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].ID != workID {
			t.Fatalf("expected sealing work %s preserved after WaitDelay, got %+v (%v)", workID, sealing, err)
		}
		if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "waitdelay-payload" {
			t.Fatalf("payload damaged after WaitDelay: %v %q", err, string(data))
		}
	})

	t.Run("cancel overlapping with exit 0 and child holding stdout preserves sealing", func(t *testing.T) {
		app := historyTestApp(t)
		app.hub = newEventHub()
		updates := app.hub.Subscribe()
		defer app.hub.Unsubscribe(updates)

		var seenWorkParent string
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			dest := args[len(args)-1]
			seenWorkParent = dest
			writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "cancel-waitdelay-payload")
			// 收到 SIGINT 后子进程继承 stdout 并由主进程以 0 退出且不输出完成行：
			// Go 的 Cmd.Wait 会优先返回取消错误掩盖 ErrWaitDelay，但仍必须保住副本。
			return newExecCmd(ctx, "/bin/sh", "-c", `trap 'sleep 4 3>&- & exit 0' INT
printf 'IOSBK_ACTIVITY 1 receiving\n' >&2
while :; do sleep 0.05; done`)
		}

		job, err := app.beginBackupJob("CONTROL", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- app.runBackupJob(job) }()
		t.Cleanup(func() { job.cancel(context.Canceled) })

		deadline := time.After(5 * time.Second)
		for {
			select {
			case raw := <-updates:
				var snap statusSnapshot
				if err := json.Unmarshal(raw, &snap); err != nil {
					t.Fatal(err)
				}
				if len(snap.Devices) > 0 && snap.Devices[0].BackupProgress != nil && snap.Devices[0].BackupProgress.Phase == "receiving" {
					goto stopOverlap
				}
			case <-deadline:
				t.Fatal("backup tool did not enter receiving phase")
			}
		}
	stopOverlap:
		if err := app.stopBackup("CONTROL", job.id); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error when completion line was missing on overlapping cancel + WaitDelay")
			}
		case <-time.After(8 * time.Second):
			t.Fatal("backup job did not finish")
		}
		if !app.configs["CONTROL"].LastBackup.IsZero() {
			t.Fatalf("LastBackup must not advance without completion line, got %v", app.configs["CONTROL"].LastBackup)
		}
		workID := filepath.Base(seenWorkParent)
		restartBackupStorage(t, app)
		stores, err := app.backupStorage.deviceStores("CONTROL")
		if err != nil || len(stores) != 1 {
			t.Fatalf("deviceStores = %d, %v", len(stores), err)
		}
		sealing, err := stores[0].SealingWork()
		if err != nil || len(sealing) != 1 || sealing[0].ID != workID {
			t.Fatalf("expected sealing work %s preserved, got %+v (%v)", workID, sealing, err)
		}
		if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "cancel-waitdelay-payload" {
			t.Fatalf("payload damaged: %v %q", err, string(data))
		}
	})
}

func TestHistoryStageSealingFailurePreservesWorkAndDoesNotAdvanceLastBackup(t *testing.T) {
	app := historyTestApp(t)
	if err := app.initializeSecurity(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.closeHistoryHTTP)
	h := app.setupRoutes()

	var seenWorkParent string
	var strayDesc string
	app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
		dest := args[len(args)-1]
		seenWorkParent = dest
		writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "stage-sealing-fail-payload")
		// 用 descriptors/<workID>.json 占位目录触发 StageSealing 返回 ErrUncertain，不依赖目录权限位（root 环境下同样有效）。
		workID := filepath.Base(dest)
		strayDesc = filepath.Join(filepath.Dir(filepath.Dir(dest)), "descriptors", workID+".json")
		if err := os.Mkdir(strayDesc, 0700); err != nil {
			t.Errorf("mkdir stray descriptor: %v", err)
		}
		return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
	}
	t.Cleanup(func() {
		if strayDesc != "" {
			_ = os.Remove(strayDesc)
		}
	})

	err := app.PerformBackup("CONTROL")
	if !errors.Is(err, backupstore.ErrUncertain) {
		t.Fatalf("StageSealing failure must fail PerformBackup with ErrUncertain, got %v", err)
	}
	if !app.configs["CONTROL"].LastBackup.IsZero() {
		t.Fatalf("LastBackup must not advance when StageSealing fails, got %v", app.configs["CONTROL"].LastBackup)
	}
	app.mu.RLock()
	opState := app.deviceOperationStates["CONTROL"]
	app.mu.RUnlock()
	if opState.BackupErrorCode != "storage_unavailable" {
		t.Fatalf("BackupErrorCode = %s, want storage_unavailable", opState.BackupErrorCode)
	}
	if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "stage-sealing-fail-payload" {
		t.Fatalf("work payload was deleted on StageSealing failure: %v %q", err, string(data))
	}

	// 清除故障占位并执行同进程在线恢复与重试：副本不得被 reclaimHistoryWork 误删，新备份须返回 409。
	if err := os.Remove(strayDesc); err != nil {
		t.Fatal(err)
	}
	strayDesc = ""
	w := historyRequest(t, app, h, http.MethodPost, "/api/backup/CONTROL", map[string]any{"mode": "auto"})
	if w.Code != http.StatusConflict {
		t.Fatalf("backup retry after StageSealing failure = %d %s, want 409", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["code"] != i18n.HistoryPendingWork || resp["error_code"] != "history_pending_work" {
		t.Fatalf("unexpected retry response: %+v", resp)
	}
	if stores, sErr := app.backupStorage.deviceStores("CONTROL"); sErr != nil {
		t.Fatalf("deviceStores: %v", sErr)
	} else {
		for _, st := range stores {
			if _, rErr := st.Recover(context.Background()); rErr != nil {
				t.Fatalf("online store.Recover after clearing fault: %v", rErr)
			}
		}
	}
	if err := app.backupStorage.reclaimHistoryWork(context.Background(), "CONTROL"); err != nil {
		t.Fatalf("reclaimHistoryWork: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(seenWorkParent, "CONTROL", "payload")); err != nil || string(data) != "stage-sealing-fail-payload" {
		t.Fatalf("reclaimHistoryWork deleted preserved work after StageSealing failure: %v %q", err, string(data))
	}
}

func TestHistoryPolicyRecoversUncertainSealingStoreOnlyWithoutReaders(t *testing.T) {
	app, h, point := historyHTTPFixture(t)
	store, err := app.backupStorage.store(point.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.Acquire(point.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	work := stagePendingSealingWork(t, app, "CONTROL", store, point, "uncertain-sealing-payload")

	// 在已处于 sealing 后制造 Commit 故障，使 store 进入 uncertain。
	descPath := filepath.Join(filepath.Dir(filepath.Dir(work.Parent)), "descriptors", work.ID+".json")
	if err := os.Mkdir(descPath, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(context.Background(), work.ID, point); !errors.Is(err, backupstore.ErrUncertain) {
		t.Fatalf("expected Commit to mark store uncertain, got %v", err)
	}
	if err := os.Remove(descPath); err != nil {
		t.Fatal(err)
	}

	app.mu.Lock()
	app.configs["CONTROL"].HistoryPolicyPending = true
	policy := app.configs["CONTROL"].History
	app.mu.Unlock()

	// 存在活跃读租约时必须返回 ErrBusy，不得抢恢复。
	if err := app.applyHistoryPolicy(context.Background(), "CONTROL", policy, nil); !errors.Is(err, backupstore.ErrBusy) {
		t.Fatalf("with active reader expected ErrBusy, got %v", err)
	}

	// 释放读租约后：在线恢复成功，随后因发现 sealing 事务返回 409 api.history_pending_work。
	lease.Close()
	w := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-retry", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("policy-retry after online recover = %d %s, want 409", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["code"] != i18n.HistoryPendingWork || resp["error_code"] != "history_pending_work" {
		t.Fatalf("unexpected 409 payload: %+v", resp)
	}
	if _, hasDetail := resp["detail"]; hasDetail {
		t.Fatalf("admission error must not leak detail: %+v", resp)
	}

	// sealing 副本完好且 AbortWork 返回 ErrConflict。
	if sealing, err := store.SealingWork(); err != nil || len(sealing) != 1 || sealing[0].ID != work.ID {
		t.Fatalf("sealing work after online recover = %+v (%v)", sealing, err)
	}
	if err := store.AbortWork(context.Background(), work.ID); !errors.Is(err, backupstore.ErrConflict) {
		t.Fatalf("AbortWork on sealing = %v, want ErrConflict", err)
	}
}

func TestSealingAdmissionGatesAcrossEndpoints(t *testing.T) {
	logs := captureStdLogs(t)
	app, h, point := historyHTTPFixture(t)
	// 配置第二个健康设备 OTHER，验证同设备阻断不影响其他设备。
	otherDir := filepath.Join(app.paths.BackupsRoot, "other-device")
	otherCfg := app.defaultBackupConfig("OTHER", "Other Phone")
	otherCfg.BackupDirectory = otherDir
	otherCfg.History = backupstore.Policy{Enabled: true, Count: 2}
	app.mu.Lock()
	app.devices["OTHER"] = &device{UDID: "OTHER", Name: "Other Phone", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB), BatteryLevel: 95, IsCharging: true}
	app.configs["OTHER"] = otherCfg
	app.mu.Unlock()

	// 启用 shortcut hook 令牌。
	aesStore, err := newAESSecretStore(testKey32(), tempSecretsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = aesStore
	creds, _, err := app.enableHookToken()
	if err != nil {
		t.Fatal(err)
	}

	// 先在干净状态下拿到一个合法的策略预览 token，再制造 sealing 事务，验证 PUT /policy 确认提交时也会被准入门禁以 409 history_pending_work 拦截。
	wPre := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
	})
	if wPre.Code != http.StatusOK {
		t.Fatalf("initial policy-preview failed: %d %s", wPre.Code, wPre.Body.String())
	}
	var preResp map[string]any
	if err := json.Unmarshal(wPre.Body.Bytes(), &preResp); err != nil {
		t.Fatal(err)
	}
	validPolicyToken, _ := preResp["token"].(string)
	if validPolicyToken == "" {
		t.Fatalf("expected non-empty preview token: %+v", preResp)
	}

	store, err := app.backupStorage.store(point.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	stagePendingSealingWork(t, app, "CONTROL", store, point, "gate-sealing-payload")

	assertAdmission := func(t *testing.T, label string, w *httptest.ResponseRecorder, wantStatus int, wantCode, wantErrCode string) {
		t.Helper()
		if w.Code != wantStatus {
			t.Fatalf("%s: status = %d, want %d (body=%s)", label, w.Code, wantStatus, w.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%s: invalid JSON: %v (%s)", label, err, w.Body.String())
		}
		if payload["code"] != wantCode || payload["error_code"] != wantErrCode {
			t.Fatalf("%s: payload = %+v, want code=%s error_code=%s", label, payload, wantCode, wantErrCode)
		}
		if _, hasDetail := payload["detail"]; hasDetail {
			t.Fatalf("%s: leaked private detail: %+v", label, payload)
		}
	}

	// 1. 手动备份 POST /api/backup/CONTROL -> 409 history_pending_work
	w := historyRequest(t, app, h, http.MethodPost, "/api/backup/CONTROL", map[string]any{"mode": "auto"})
	assertAdmission(t, "manual backup", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")

	// 2. 快捷指令 POST /hooks/backup?device=<id> -> 409 history_pending_work
	req := httptest.NewRequest(http.MethodPost, "/hooks/backup?device="+hookDeviceID("CONTROL")+"&token="+creds.Token, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assertAdmission(t, "shortcut backup", rr, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")

	// 3. 策略预览（开启与关闭）-> 409 history_pending_work
	for _, enabled := range []bool{true, false} {
		w = historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
			"policy": map[string]any{"enabled": enabled, "count": 2},
		})
		assertAdmission(t, "policy-preview", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")
	}

	// 4. 策略修改 PUT /api/backup-history/CONTROL/policy（携带先前有效 token）-> 409 且不写 HistoryPolicyPending
	w = historyRequest(t, app, h, http.MethodPut, "/api/backup-history/CONTROL/policy", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
		"token":  validPolicyToken,
	})
	assertAdmission(t, "policy PUT", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")
	app.mu.RLock()
	pendingAfterPut := app.configs["CONTROL"].HistoryPolicyPending
	app.mu.RUnlock()
	if pendingAfterPut {
		t.Fatal("rejected policy change must not persist HistoryPolicyPending")
	}

	// 5. 更改备份目录 POST /api/save-config/CONTROL -> 409 且不改目录、不失效索引缓存
	app.mu.RLock()
	beforeDir := app.configs["CONTROL"].BackupDirectory
	app.mu.RUnlock()
	mgr := app.backupIndexManager()
	mgr.mu.Lock()
	beforeEpoch := mgr.epochs["CONTROL"]
	mgr.mu.Unlock()
	app.mu.Lock()
	app.backupIndexStatuses["CONTROL"] = backupIndexBrief{OverviewStatus: "ready"}
	app.mu.Unlock()

	newDir := filepath.Join(app.paths.BackupsRoot, "relocated")
	w = historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
		"backup_directory": newDir,
	})
	assertAdmission(t, "save-config dir change", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")
	app.mu.RLock()
	gotDirAfterReject := app.configs["CONTROL"].BackupDirectory
	app.mu.RUnlock()
	if gotDirAfterReject != beforeDir {
		t.Fatalf("directory changed on 409: got %s, want %s", gotDirAfterReject, beforeDir)
	}
	mgr.mu.Lock()
	afterEpoch := mgr.epochs["CONTROL"]
	mgr.mu.Unlock()
	app.mu.RLock()
	brief, hasBrief := app.backupIndexStatuses["CONTROL"]
	app.mu.RUnlock()
	if afterEpoch != beforeEpoch || !hasBrief || brief.OverviewStatus != "ready" {
		t.Fatalf("rejected directory change invalidated index cache: epoch %d->%d hasBrief=%v brief=%+v", beforeEpoch, afterEpoch, hasBrief, brief)
	}

	// 6. 非改目录配置保存 -> 200 OK
	w = historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
		"min_battery_level": 35,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("non-directory save-config failed: %d %s", w.Code, w.Body.String())
	}
	app.mu.RLock()
	gotMinBattery := app.configs["CONTROL"].MinBatteryLevel
	app.mu.RUnlock()
	if gotMinBattery != 35 {
		t.Fatalf("min_battery_level = %d, want 35", gotMinBattery)
	}

	// 7. 其他设备 OTHER 备份不受影响 -> 202 Accepted
	app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
		dest := args[len(args)-1]
		writeHistoryBackup(t, filepath.Join(dest, "OTHER"), "finished", "other-ok")
		return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
	}
	w = historyRequest(t, app, h, http.MethodPost, "/api/backup/OTHER", map[string]any{"mode": "auto"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("other device backup blocked: %d %s", w.Code, w.Body.String())
	}
	waitForBackupIdle(t, app, "OTHER")

	// 8. 多 Store：1 个 sealing + 1 个 unavailable -> 仍返回 409（优先保护待提交副本）并记录告警日志
	extraBrokenID, err := backupstore.NewID()
	if err != nil {
		t.Fatal(err)
	}
	app.backupStorage.mu.Lock()
	app.backupStorage.locations.Stores = append(app.backupStorage.locations.Stores, historyLocation{
		ID:   extraBrokenID,
		UDID: "CONTROL",
		Path: filepath.Join(app.paths.BackupsRoot, ".iosbackup-history", "v1", "missing-disk"),
	})
	app.backupStorage.unavailable[extraBrokenID] = os.ErrNotExist
	app.backupStorage.mu.Unlock()

	logs.Reset()
	w = historyRequest(t, app, h, http.MethodPost, "/api/backup/CONTROL", map[string]any{"mode": "auto"})
	assertAdmission(t, "multi-store sealing+unavailable", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")
	if !strings.Contains(logs.String(), "event=backup.history_store_unavailable_with_sealing") {
		t.Fatalf("expected event=backup.history_store_unavailable_with_sealing log, got: %s", logs.String())
	}

	// 9. 空纪元但存在已确认 sealing 时，关闭历史仍必须返回 409（绝不绕过 confirmed sealing）
	savedState := app.backupStorage.locations.Devices["CONTROL"]
	app.backupStorage.mu.Lock()
	noEpoch := savedState
	noEpoch.EpochID = ""
	app.backupStorage.locations.Devices["CONTROL"] = noEpoch
	app.backupStorage.mu.Unlock()
	w = historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
	})
	assertAdmission(t, "empty-epoch with confirmed sealing", w, http.StatusConflict, i18n.HistoryPendingWork, "history_pending_work")
	app.backupStorage.mu.Lock()
	app.backupStorage.locations.Devices["CONTROL"] = savedState
	app.backupStorage.mu.Unlock()

	// 10. 仅存在 unavailable（内含 os.ErrNotExist）-> 503 history_unavailable，绝不被 historyError 误判为 404
	app.backupStorage.mu.Lock()
	app.backupStorage.unavailable[point.StoreID] = os.ErrNotExist
	app.backupStorage.mu.Unlock()

	w = historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": true, "count": 2},
	})
	assertAdmission(t, "policy-preview unavailable os.ErrNotExist", w, http.StatusServiceUnavailable, i18n.HistoryUnavailable, "history_unavailable")

	w = historyRequest(t, app, h, http.MethodPost, "/api/backup/CONTROL", map[string]any{"mode": "auto"})
	assertAdmission(t, "manual backup unavailable", w, http.StatusServiceUnavailable, i18n.HistoryUnavailable, "history_unavailable")

	req = httptest.NewRequest(http.MethodPost, "/hooks/backup?device="+hookDeviceID("CONTROL")+"&token="+creds.Token, nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assertAdmission(t, "shortcut backup unavailable", rr, http.StatusServiceUnavailable, i18n.HistoryUnavailable, "history_unavailable")

	w = historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
		"backup_directory": newDir,
	})
	assertAdmission(t, "save-config dir unavailable", w, http.StatusServiceUnavailable, i18n.HistoryUnavailable, "history_unavailable")
}

func TestSchedulerSealingGateAndOnlineRecovery(t *testing.T) {
	setupSchedulerApp := func(t *testing.T) (*application, backupstore.Point, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		app, _, point := historyHTTPFixture(t)
		app.mu.Lock()
		cfg := app.configs["CONTROL"]
		cfg.AutoBackupEnabled = true
		cfg.StartTime = "00:00"
		cfg.EndTime = "00:00"
		cfg.BackupInterval = 1
		cfg.LastBackup = time.Now().Add(-3 * time.Hour)
		app.devices["CONTROL"].LastBackup = cfg.LastBackup
		app.mu.Unlock()

		var pairCalls atomic.Int32
		var backupCalls atomic.Int32
		app.cmdRunner = func(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
			if strings.Contains(name, "idevicepair") {
				pairCalls.Add(1)
				return []byte("SUCCESS: Validated pairing"), nil
			}
			if strings.Contains(name, "ideviceinfo") {
				for _, a := range args {
					if a == "BatteryCurrentCapacity" {
						return []byte("90\n"), nil
					}
					if a == "ExternalConnected" || a == "BatteryIsCharging" {
						return []byte("true\n"), nil
					}
					if a == "DeviceName" {
						return []byte("Test phone\n"), nil
					}
				}
			}
			return []byte("ok\n"), nil
		}
		app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
			backupCalls.Add(1)
			dest := args[len(args)-1]
			writeHistoryBackup(t, filepath.Join(dest, "CONTROL"), "finished", "scheduled-ok")
			return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
		}
		return app, point, &pairCalls, &backupCalls
	}

	t.Run("sealing skips silently before pairing probe", func(t *testing.T) {
		app, point, pairCalls, backupCalls := setupSchedulerApp(t)
		store, err := app.backupStorage.store(point.StoreID)
		if err != nil {
			t.Fatal(err)
		}
		stagePendingSealingWork(t, app, "CONTROL", store, point, "scheduler-skip")

		app.mu.Lock()
		cfg := *app.configs["CONTROL"]
		app.checkInProgress["CONTROL"] = true
		app.mu.Unlock()
		app.checkAndBackup("CONTROL", cfg, deviceStatus{UDID: "CONTROL", Connection: connectionTypeDesc(connectTypeUSB), IsOnline: true})

		if pairCalls.Load() != 0 || backupCalls.Load() != 0 {
			t.Fatalf("scheduler must skip before pairing when sealing exists: pair=%d backup=%d", pairCalls.Load(), backupCalls.Load())
		}
	})

	t.Run("unavailable skips silently before pairing probe", func(t *testing.T) {
		app, point, pairCalls, backupCalls := setupSchedulerApp(t)
		app.backupStorage.mu.Lock()
		app.backupStorage.unavailable[point.StoreID] = errors.New("disk offline")
		app.backupStorage.mu.Unlock()

		app.mu.Lock()
		cfg := *app.configs["CONTROL"]
		app.checkInProgress["CONTROL"] = true
		app.mu.Unlock()
		app.checkAndBackup("CONTROL", cfg, deviceStatus{UDID: "CONTROL", Connection: connectionTypeDesc(connectTypeUSB), IsOnline: true})

		if pairCalls.Load() != 0 || backupCalls.Load() != 0 {
			t.Fatalf("scheduler must skip before pairing when store unavailable: pair=%d backup=%d", pairCalls.Load(), backupCalls.Load())
		}
	})

	t.Run("opened uncertain store without sealing recovers online and runs backup", func(t *testing.T) {
		app, point, pairCalls, backupCalls := setupSchedulerApp(t)
		store, err := app.backupStorage.store(point.StoreID)
		if err != nil {
			t.Fatal(err)
		}
		// 构造一个无 sealing 但处于 uncertain 的已打开 Store。
		work, err := store.NewWork("uncertain-auto")
		if err != nil {
			t.Fatal(err)
		}
		writeHistoryBackup(t, work.Directory, "finished", "old-aborted")
		descPath := filepath.Join(filepath.Dir(filepath.Dir(work.Parent)), "descriptors", work.ID+".json")
		if err := os.Mkdir(descPath, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Commit(context.Background(), work.ID, point); !errors.Is(err, backupstore.ErrUncertain) {
			t.Fatalf("expected ErrUncertain, got %v", err)
		}
		if err := os.Remove(descPath); err != nil {
			t.Fatal(err)
		}

		app.mu.Lock()
		cfg := *app.configs["CONTROL"]
		app.checkInProgress["CONTROL"] = true
		app.mu.Unlock()
		app.checkAndBackup("CONTROL", cfg, deviceStatus{UDID: "CONTROL", Connection: connectionTypeDesc(connectTypeUSB), IsOnline: true})

		if pairCalls.Load() == 0 || backupCalls.Load() != 1 {
			t.Fatalf("scheduler should recover uncertain store online and run backup: pair=%d backup=%d", pairCalls.Load(), backupCalls.Load())
		}
	})
}

func TestSealingScanConcurrencyBarriers(t *testing.T) {
	waitForInProgress := func(t *testing.T, app *application, udid string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			app.mu.RLock()
			busy := app.backupInProgress[udid]
			app.mu.RUnlock()
			if busy {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for backupInProgress[%s]", udid)
	}

	t.Run("beginBackupJobWithOptions re-verifies offline, removal, and auto-disabled after scan", func(t *testing.T) {
		cases := []struct {
			name    string
			opts    backupJobOptions
			mutate  func(app *application)
			wantErr func(error) bool
		}{
			{
				name: "device goes offline mid-scan",
				opts: backupJobOptions{source: "manual", checkBusyProbe: true, checkBatteryGate: true, request: backupRequest{Mode: "auto"}},
				mutate: func(app *application) {
					app.mu.Lock()
					app.devices["CONTROL"].IsOnline = false
					app.mu.Unlock()
				},
				wantErr: func(err error) bool {
					var te *i18n.Error
					return errors.As(err, &te) && te.Code == i18n.Offline
				},
			},
			{
				name: "device removal starts mid-scan",
				opts: backupJobOptions{source: "manual", checkBusyProbe: true, request: backupRequest{Mode: "auto"}},
				mutate: func(app *application) {
					app.mu.Lock()
					app.deviceRemovalPending["CONTROL"] = true
					app.mu.Unlock()
				},
				wantErr: func(err error) bool { return errors.Is(err, errDeviceRemovalPending) },
			},
			{
				name: "auto backup disabled mid-scan",
				opts: backupJobOptions{automatic: true, source: "automatic", checkSchedule: true, request: backupRequest{Mode: "auto"}},
				mutate: func(app *application) {
					app.mu.Lock()
					app.configs["CONTROL"].AutoBackupEnabled = false
					app.mu.Unlock()
				},
				wantErr: func(err error) bool {
					var te *i18n.Error
					return errors.As(err, &te) && te.Code == i18n.Busy
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				app, _, _ := historyHTTPFixture(t)
				app.mu.Lock()
				app.configs["CONTROL"].AutoBackupEnabled = true
				app.configs["CONTROL"].StartTime = "00:00"
				app.configs["CONTROL"].EndTime = "00:00"
				app.configs["CONTROL"].BackupInterval = 1
				app.configs["CONTROL"].LastBackup = time.Now().Add(-3 * time.Hour)
				app.mu.Unlock()

				// 锁住 backupStorage.mu，让 beginBackupJobWithOptions 停在 scanSealingWork 入口。
				app.backupStorage.mu.Lock()
				errCh := make(chan error, 1)
				go func() {
					_, err := app.beginBackupJobWithOptions("CONTROL", "", "", tc.opts)
					errCh <- err
				}()
				waitForInProgress(t, app, "CONTROL")
				tc.mutate(app)
				app.backupStorage.mu.Unlock()

				err := <-errCh
				if !tc.wantErr(err) {
					t.Fatalf("unexpected error after mid-scan mutation: %v", err)
				}
				app.mu.RLock()
				stillBusy := app.backupInProgress["CONTROL"]
				app.mu.RUnlock()
				if stillBusy {
					t.Fatal("backupInProgress was not rolled back after re-verification rejection")
				}
			})
		}
	})

	t.Run("save-config directory change releases configPersistMu during scan and re-merges concurrent edit", func(t *testing.T) {
		app, h, _ := historyHTTPFixture(t)
		newDir := filepath.Join(app.paths.BackupsRoot, "merged-dir")

		app.backupStorage.mu.Lock()
		dirDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			dirDone <- historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
				"backup_directory": newDir,
			})
		}()
		waitForInProgress(t, app, "CONTROL")

		// 在目录变更扫描暂停期间，另一请求修改非目录字段必须立即成功（证明 configPersistMu 已释放）。
		otherDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			otherDone <- historyRequest(t, app, h, http.MethodPost, "/api/save-config/CONTROL", map[string]any{
				"min_battery_level": 44,
			})
		}()
		select {
		case wOther := <-otherDone:
			if wOther.Code != http.StatusOK {
				app.backupStorage.mu.Unlock()
				t.Fatalf("concurrent non-dir save failed: %d %s", wOther.Code, wOther.Body.String())
			}
		case <-time.After(2 * time.Second):
			app.backupStorage.mu.Unlock()
			t.Fatal("concurrent non-dir save was blocked by configPersistMu during sealing scan")
		}

		app.backupStorage.mu.Unlock()
		wDir := <-dirDone
		if wDir.Code != http.StatusOK {
			t.Fatalf("directory save failed: %d %s", wDir.Code, wDir.Body.String())
		}
		app.mu.RLock()
		gotDir := app.configs["CONTROL"].BackupDirectory
		gotMinBattery := app.configs["CONTROL"].MinBatteryLevel
		app.mu.RUnlock()
		if gotDir != newDir {
			t.Fatalf("backup_directory = %s, want %s", gotDir, newDir)
		}
		if gotMinBattery != 44 {
			t.Fatalf("concurrent edit lost on re-merge: min_battery_level = %d, want 44", gotMinBattery)
		}
	})

	t.Run("prepareHistoryPolicyChange does not hold configPersistMu during scan", func(t *testing.T) {
		app, h, _ := historyHTTPFixture(t)
		otherCfg := app.defaultBackupConfig("OTHER", "Other Phone")
		app.mu.Lock()
		app.devices["OTHER"] = &device{UDID: "OTHER", Name: "Other Phone", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB), BatteryLevel: 90, IsCharging: true}
		app.configs["OTHER"] = otherCfg
		app.mu.Unlock()

		app.backupStorage.mu.Lock()
		policyDone := make(chan error, 1)
		go func() {
			work, err := app.prepareHistoryPolicyChange(context.Background(), "CONTROL", backupstore.Policy{Enabled: true, Count: 4}, nil)
			if err == nil && work != nil {
				work.release()
			}
			policyDone <- err
		}()
		waitForInProgress(t, app, "CONTROL")

		// 跨设备配置保存必须立刻完成，不被 policy 扫描阻塞。
		saveDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			saveDone <- historyRequest(t, app, h, http.MethodPost, "/api/save-config/OTHER", map[string]any{
				"min_battery_level": 55,
			})
		}()
		select {
		case w := <-saveDone:
			if w.Code != http.StatusOK {
				app.backupStorage.mu.Unlock()
				t.Fatalf("cross-device config save failed: %d %s", w.Code, w.Body.String())
			}
		case <-time.After(2 * time.Second):
			app.backupStorage.mu.Unlock()
			t.Fatal("prepareHistoryPolicyChange held configPersistMu during sealing scan")
		}

		app.backupStorage.mu.Unlock()
		if err := <-policyDone; err != nil {
			t.Fatalf("prepareHistoryPolicyChange: %v", err)
		}
	})
}

func TestPrepareBackupHistoryDefensiveRejectionKeepsJobStoreValid(t *testing.T) {
	app, _, point := historyHTTPFixture(t)
	jobsDir := filepath.Join(app.paths.ConfigsRoot, "jobs")
	jobStore := openJobTestStore(t, jobsDir, defaultBackupJobLimits())
	app.backupJobRecords = jobStore

	// 先通过准入登记任务，再在 prepareBackupHistory 前写入 sealing 事务，触发防御性延迟拒绝。
	job, err := app.beginBackupJob("CONTROL", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	store, err := app.backupStorage.store(point.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	stagePendingSealingWork(t, app, "CONTROL", store, point, "defensive-reject")

	err = app.runBackupJob(job)
	if err == nil {
		t.Fatal("expected defensive sealing rejection in prepareBackupHistory")
	}
	var translated *i18n.Error
	if !errors.As(err, &translated) || translated.Code != i18n.HistoryPendingWork {
		t.Fatalf("expected api.history_pending_work, got %v", err)
	}

	app.mu.RLock()
	opState := app.deviceOperationStates["CONTROL"]
	app.mu.RUnlock()
	if opState.BackupErrorCode != "storage_unavailable" || opState.LastBackupMessageCode != i18n.HistoryPendingWork {
		t.Fatalf("unexpected operation state: code=%s msg=%s", opState.BackupErrorCode, opState.LastBackupMessageCode)
	}

	syncJobs(t, jobStore)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := jobStore.close(ctx); err != nil {
		t.Fatal(err)
	}
	app.backupJobRecords = nil

	// 重新打开 backupJobStore，确认落盘记录完全符合白名单且无 Truncated / 隔离文件。
	reloaded := openJobTestStore(t, jobsDir, defaultBackupJobLimits())
	summary, events, ok := reloaded.events(job.id, 0, 100)
	if !ok {
		t.Fatal("expected persisted job record after reload")
	}
	if summary.ErrorCode != "storage_unavailable" || summary.Truncated || len(events) == 0 {
		t.Fatalf("unexpected reloaded job record: summary=%+v events=%d", summary, len(events))
	}
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "corrupt") || strings.Contains(entry.Name(), "quarantine") {
			t.Fatalf("unexpected quarantined job file: %s", entry.Name())
		}
	}
}

func TestEmptyEpochRejectsOpenedStoreBusyOnDisablePolicyPut(t *testing.T) {
	app, h, point := historyHTTPFixture(t)
	store, err := app.backupStorage.store(point.StoreID)
	if err != nil {
		t.Fatal(err)
	}

	// 清空 EpochID 模拟仅登记了已打开 Store 但无纪元的状态，先签发合法关闭历史预览 token。
	app.backupStorage.mu.Lock()
	delete(app.backupStorage.locations.Devices, "CONTROL")
	app.backupStorage.mu.Unlock()

	wPre := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
	})
	if wPre.Code != http.StatusOK {
		t.Fatalf("initial disable preview failed: %d %s", wPre.Code, wPre.Body.String())
	}
	var preResp map[string]any
	if err := json.Unmarshal(wPre.Body.Bytes(), &preResp); err != nil {
		t.Fatal(err)
	}
	token, _ := preResp["token"].(string)
	if token == "" {
		t.Fatalf("missing preview token: %+v", preResp)
	}

	// 持有读租约并让已打开 Store 进入 uncertain：此时 PUT /policy 尝试在线恢复会得到 ErrBusy，
	// 空纪元例外绝不能放行已打开 Store 的恢复失败。
	lease, err := store.Acquire(point.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	work, err := store.NewWork("empty-epoch-busy")
	if err != nil {
		t.Fatal(err)
	}
	writeHistoryBackup(t, work.Directory, "finished", "busy-payload")
	descPath := filepath.Join(filepath.Dir(filepath.Dir(work.Parent)), "descriptors", work.ID+".json")
	if err := os.Mkdir(descPath, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(context.Background(), work.ID, point); !errors.Is(err, backupstore.ErrUncertain) {
		t.Fatalf("expected ErrUncertain, got %v", err)
	}
	if err := os.Remove(descPath); err != nil {
		t.Fatal(err)
	}

	wPut := historyRequest(t, app, h, http.MethodPut, "/api/backup-history/CONTROL/policy", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
		"token":  token,
	})
	if wPut.Code != http.StatusConflict {
		t.Fatalf("empty-epoch PUT with busy opened store = %d %s, want 409", wPut.Code, wPut.Body.String())
	}
	var putResp map[string]any
	if err := json.Unmarshal(wPut.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["code"] != i18n.Busy {
		t.Fatalf("expected api.busy, got %+v", putResp)
	}

	app.mu.RLock()
	cfg := cloneBackupConfig(app.configs["CONTROL"])
	app.mu.RUnlock()
	if !cfg.History.Enabled || cfg.HistoryPolicyPending {
		t.Fatalf("config must remain untouched after busy rejection: enabled=%v pending=%v", cfg.History.Enabled, cfg.HistoryPolicyPending)
	}

	// 额外覆盖启动阶段：Open 成功但 Recover 失败（磁盘上存在真实库且有异常事务/描述符）时，
	// 即使无纪元也不允许空纪元例外放行关闭历史。
	_ = lease.Close()
	strayDesc := filepath.Join(filepath.Dir(filepath.Dir(work.Parent)), "descriptors", work.ID+".json")
	if err := os.WriteFile(strayDesc, []byte(`{"bad":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	app.backupStorage.mu.Lock()
	delete(app.backupStorage.locations.Devices, "CONTROL")
	if err := app.backupStorage.save(); err != nil {
		app.backupStorage.mu.Unlock()
		t.Fatal(err)
	}
	app.backupStorage.mu.Unlock()
	restartBackupStorage(t, app)

	wPreview := historyRequest(t, app, h, http.MethodPost, "/api/backup-history/CONTROL/policy-preview", map[string]any{
		"policy": map[string]any{"enabled": false, "count": 2},
	})
	if wPreview.Code != http.StatusServiceUnavailable {
		t.Fatalf("empty-epoch preview with startup Recover failure = %d %s, want 503", wPreview.Code, wPreview.Body.String())
	}
	var previewResp map[string]any
	if err := json.Unmarshal(wPreview.Body.Bytes(), &previewResp); err != nil {
		t.Fatal(err)
	}
	if previewResp["code"] != i18n.HistoryUnavailable || previewResp["error_code"] != "history_unavailable" {
		t.Fatalf("unexpected 503 payload: %+v", previewResp)
	}
}

func TestMultiStoreAdmissionAggregatesDeterministicallyAcrossStoreIDs(t *testing.T) {
	// 交换两份 Store ID 顺序（一个为在线恢复 ErrBusy，一个为启动缺盘 os.ErrNotExist），
	// 验证准入聚合按原因优先级稳定返回 503 api.history_unavailable，不依赖随机 Store ID 排序。
	for _, tc := range []struct {
		name      string
		missingID string
	}{
		{name: "missing_id_sorts_before_busy_store", missingID: "00000000000000000000000000000001"},
		{name: "missing_id_sorts_after_busy_store", missingID: "fffffffffffffffffffffffffffffffe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, h, point := historyHTTPFixture(t)
			store, err := app.backupStorage.store(point.StoreID)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := store.Acquire(point.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()

			work, err := store.NewWork("multi-store-busy")
			if err != nil {
				t.Fatal(err)
			}
			writeHistoryBackup(t, work.Directory, "finished", "busy")
			descPath := filepath.Join(filepath.Dir(filepath.Dir(work.Parent)), "descriptors", work.ID+".json")
			if err := os.Mkdir(descPath, 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Commit(context.Background(), work.ID, point); !errors.Is(err, backupstore.ErrUncertain) {
				t.Fatalf("expected ErrUncertain, got %v", err)
			}
			if err := os.Remove(descPath); err != nil {
				t.Fatal(err)
			}

			app.backupStorage.mu.Lock()
			app.backupStorage.locations.Stores = append(app.backupStorage.locations.Stores, historyLocation{
				ID:   tc.missingID,
				UDID: "CONTROL",
				Path: filepath.Join(app.paths.BackupsRoot, ".iosbackup-history", "v1", "missing-"+tc.name),
			})
			app.backupStorage.unavailable[tc.missingID] = os.ErrNotExist
			app.backupStorage.mu.Unlock()

			w := historyRequest(t, app, h, http.MethodPost, "/api/backup/CONTROL", map[string]any{"mode": "auto"})
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d %s, want 503", w.Code, w.Body.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if payload["code"] != i18n.HistoryUnavailable || payload["error_code"] != "history_unavailable" {
				t.Fatalf("unexpected payload: %+v", payload)
			}
		})
	}
}
