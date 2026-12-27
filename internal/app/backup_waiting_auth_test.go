package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"iosbackup/internal/backupstore"
	notificationpkg "iosbackup/internal/notification"
)

type captureWaitingAuthNotifier struct {
	mu       sync.Mutex
	messages []notificationpkg.Message
	ch       chan notificationpkg.Message
}

func (c *captureWaitingAuthNotifier) Send(m *notificationpkg.Message) error {
	cp := notificationpkg.CloneMessage(*m)
	c.mu.Lock()
	c.messages = append(c.messages, cp)
	c.mu.Unlock()
	if c.ch != nil {
		select {
		case c.ch <- cp:
		default:
		}
	}
	return nil
}
func (c *captureWaitingAuthNotifier) GetName() string { return "Bark_capture" }
func (c *captureWaitingAuthNotifier) IsEnabled() bool { return true }
func (c *captureWaitingAuthNotifier) Validate() error { return nil }

func TestWatchdogSeqZeroWaitingAuthorizationSetsActivityAndNotifiesOnce(t *testing.T) {
	act := &backupActivity{last: time.Now().Add(-time.Minute), phase: "preparing"}
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	update, internal := act.observe("IOSBK_ACTIVITY 0 waiting_authorization", "STDERR", at)
	if !internal {
		t.Fatal("expected IOSBK_ACTIVITY frame to be marked internal")
	}
	if update.Phase != "waiting_authorization" {
		t.Fatalf("phase = %q, want waiting_authorization", update.Phase)
	}
	if !update.LastActivityAt.Equal(at) {
		t.Fatalf("LastActivityAt = %v, want %v (seq==0 phase transition must refresh activity)", update.LastActivityAt, at)
	}

	app := newApplication()
	app.paths.BackupBase = t.TempDir()
	app.runtimeConfig.BackupAuthorizationTimeout = 5 * time.Minute
	capture := &captureWaitingAuthNotifier{ch: make(chan notificationpkg.Message, 4)}
	mgr := newNotificationManager()
	defer mgr.Close()
	if err := mgr.AddNotifier(capture); err != nil {
		t.Fatalf("AddNotifier: %v", err)
	}
	mgr.SetRules(map[string][]string{string(notificationBackupWaitingAuthorization): {capture.GetName()}})
	app.replaceNotificationManager(mgr)

	udid := "TEST-AUTH-WAIT-01"
	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Name: "Bedtime iPhone", Connection: connectTypeNetwork}
	app.mu.Unlock()
	app.startBackupProgress(udid, at)

	script := filepath.Join(t.TempDir(), "fake-backup.sh")
	body := "#!/bin/sh\n" +
		"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
		"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
		"printf 'IOSBK_ACTIVITY 1 waiting_authorization\\n' >&2\n" +
		"printf 'Backup Successful.\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("write fake script: %v", err)
	}
	app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
		return newExecCmd(ctx, script)
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	dev := &device{UDID: udid, Name: "Bedtime iPhone", Connection: connectTypeNetwork}
	outcome := app.runBackupCommandOutcome(ctx, cancel, dev, "job-auth-once", t.TempDir())
	if outcome.Err != nil {
		t.Fatalf("runBackupCommandOutcome failed: %v", outcome.Err)
	}
	select {
	case msg := <-capture.ch:
		if msg.Type != notificationBackupWaitingAuthorization {
			t.Fatalf("type = %q, want %q", msg.Type, notificationBackupWaitingAuthorization)
		}
		if msg.BarkLevel != "timeSensitive" || msg.BarkGroup != "iosbackup-auth" {
			t.Fatalf("unexpected Bark urgent fields: level=%q group=%q", msg.BarkLevel, msg.BarkGroup)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for backup_waiting_authorization notification")
	}
	mgr.Close()
	capture.mu.Lock()
	count := len(capture.messages)
	capture.mu.Unlock()
	if count != 1 {
		t.Fatalf("waiting_authorization notifications sent = %d, want 1", count)
	}
}

func TestConnectBackupProgressPreservesCompletedLocalAndHookStatusExposesETA(t *testing.T) {
	app := newApplication()
	udid := "TEST-AUTH-ETA-01"
	job := &backupJob{id: "job-eta-1", udid: udid}
	app.mu.Lock()
	app.backupJobs[udid] = job
	app.mu.Unlock()
	app.startBackupProgress(udid, time.Now())

	tracker := &copyETATracker{}
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if eta := tracker.estimate(t0, backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 100, TotalBytes: 1000}); eta != nil {
		t.Fatalf("expected nil ETA on first sample, got %d", *eta)
	}
	if eta := tracker.estimate(t0.Add(2*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 300, TotalBytes: 1000}); eta != nil {
		t.Fatalf("expected nil ETA before 3s warmup, got %d", *eta)
	}
	eta := tracker.estimate(t0.Add(4*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 500, TotalBytes: 1000})
	if eta == nil || *eta <= 0 {
		t.Fatalf("expected positive ETA after 4s, got %v", eta)
	}

	app.reportHistoryPreparationWithMeta(job, backupstore.CopyReport{
		Phase: "copying", Mode: "clone", Bytes: 500, TotalBytes: 1000, TotalsKnown: true,
	}, "cold", eta)

	dto := deviceStatusDTO{
		UDID:            udid,
		Name:            "iPhone",
		Online:          true,
		BackupJobActive: true,
		BackupState:     "running",
		BackupProgress: &backupProgressDTO{
			State: "preparing",
			Phase: "local_copying",
			Local: &backupLocalProgress{Phase: "copying", Mode: "clone", Source: "cold", Bytes: 500, TotalBytes: 1000, TotalsKnown: true, ETASeconds: eta},
		},
	}
	entry := hookStatusEntry(dto, "en")
	prog, ok := entry["progress"].(map[string]any)
	if !ok {
		t.Fatalf("missing progress map: %#v", entry)
	}
	if prog["local"] == nil || prog["eta_seconds"] != *eta {
		t.Fatalf("hookStatusEntry missing local/eta_seconds: %#v", prog)
	}

	app.connectBackupProgress(job)
	app.mu.RLock()
	afterConnect := app.backupProgress[udid]
	app.mu.RUnlock()
	if afterConnect.Local == nil || afterConnect.Local.Phase != "completed" || afterConnect.Local.ETASeconds != nil {
		t.Fatalf("connectBackupProgress should retain completed local summary without ETA: %#v", afterConnect.Local)
	}
	if afterConnect.LastActivityAt.IsZero() {
		t.Fatal("connectBackupProgress must record LastActivityAt")
	}

	app.applyBackupProgressUpdate(udid, backupProgressUpdate{Phase: "waiting_authorization", LastActivityAt: time.Now()}, time.Now(), job.id)
	app.mu.RLock()
	duringAuth := app.backupProgress[udid]
	app.mu.RUnlock()
	if duringAuth.State != backupProgressRunning || duringAuth.Phase != "waiting_authorization" {
		t.Fatalf("unexpected auth state: %#v", duringAuth)
	}
	if duringAuth.Local != nil {
		t.Fatalf("expected Local to clear as soon as waiting_authorization begins: %#v", duringAuth.Local)
	}

	// Verify copyETATracker returns nil on stall (>15s without byte progress) and avoids float->int overflow.
	if eta := tracker.estimate(t0.Add(25*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 500, TotalBytes: 1000}); eta != nil {
		t.Fatalf("expected nil ETA when stalled >15s, got %d", *eta)
	}
	slowTracker := &copyETATracker{startedAt: t0, lastAt: t0.Add(4 * time.Second), lastBytes: 1, emaRate: 1e-18}
	if eta := slowTracker.estimate(t0.Add(5*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 1, TotalBytes: 1 << 50}); eta != nil {
		t.Fatalf("expected nil ETA on extreme overflow rate, got %d", *eta)
	}

	// Full backup with only "waiting" local state must NOT be promoted to completed local snapshot.
	jobFull := &backupJob{id: "job-full-1", udid: udid}
	app.mu.Lock()
	app.backupJobs[udid] = jobFull
	app.mu.Unlock()
	app.startBackupProgress(udid, time.Now())
	app.reportHistoryPreparation(jobFull, backupstore.CopyReport{Phase: "waiting"})
	app.connectBackupProgress(jobFull)
	app.mu.RLock()
	afterFullConnect := app.backupProgress[udid]
	app.mu.RUnlock()
	if afterFullConnect.Local != nil {
		t.Fatalf("full backup without local copy must not retain completed Local snapshot: %#v", afterFullConnect.Local)
	}
}

func TestNotificationConfigLoadDoesNotRewriteV161DiskConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "notification_configs.json")
	v161Raw := `{"schema_version":1,"config":{"enabled":true,"language":"zh-CN","telegram_configs":[],"email_configs":[],"wecom_configs":[],"bark_configs":[],"webhook_configs":[],"notification_rules":{"backup_failed":["Bark_1"],"backup_check_attention":[],"backup_history_attention":[]},"notification_templates":{"backup_failed":""}}}`
	if err := os.WriteFile(cfgPath, []byte(v161Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newNotificationConfigStore(cfgPath, nil)
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load v1.6.1 config: %v", err)
	}
	// In-memory rule migration must still inherit backup_failed for post-v1.6.1 events.
	if got := loaded.NotificationRules[string(notificationBackupWaitingAuthorization)]; len(got) != 1 || got[0] != "Bark_1" {
		t.Fatalf("in-memory migrated waiting_auth rule = %#v, want [Bark_1]", got)
	}
	if got := loaded.NotificationRules[string(notificationBackupStale)]; len(got) != 1 || got[0] != "Bark_1" {
		t.Fatalf("in-memory migrated backup_stale rule = %#v, want [Bark_1]", got)
	}
	// On-disk JSON must remain untouched so rolling back to v1.6.1 never breaks notification initialization.
	afterRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRaw) != v161Raw {
		t.Fatalf("v1.6.1 config file was unexpectedly rewritten on load:\ngot:  %s\nwant: %s", string(afterRaw), v161Raw)
	}
}

func TestNotificationConfigSavePreservesV161RollbackCompatibility(t *testing.T) {
	v161KnownEvents := map[string]bool{
		string(notificationBackupStart): true, string(notificationBackupSuccess): true, string(notificationBackupFailed): true,
		string(notificationpkg.BackupCheckAttention): true, string(notificationpkg.BackupHistoryAttention): true,
		string(notificationDeviceOnline): true, string(notificationDeviceOffline): true, string(notificationSystemError): true,
	}
	assertDiskOnlyV161Events := func(t *testing.T, cfgPath string) {
		t.Helper()
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read disk config: %v", err)
		}
		var env notificationConfigEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal disk config: %v", err)
		}
		for k := range env.Config.NotificationRules {
			if !v161KnownEvents[k] {
				t.Fatalf("disk notification_rules contains non-v1.6.1 event %q: %s", k, string(raw))
			}
		}
		for k := range env.Config.NotificationTemplates {
			if !v161KnownEvents[k] {
				t.Fatalf("disk notification_templates contains non-v1.6.1 event %q: %s", k, string(raw))
			}
		}
	}

	// 1) Upgrading from v1.6.1 and only changing notification language must stay v1.6.1-compatible on disk.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "notification_configs.json")
	v161Raw := `{"schema_version":1,"config":{"enabled":true,"language":"zh-CN","telegram_configs":[],"email_configs":[],"wecom_configs":[],"bark_configs":[],"webhook_configs":[],"notification_rules":{"backup_failed":["Bark_1"],"backup_check_attention":["Bark_1"],"backup_history_attention":["Bark_1"]},"notification_templates":{"backup_failed":""}}}`
	if err := os.WriteFile(cfgPath, []byte(v161Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newNotificationConfigStore(cfgPath, nil)
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.Language = "en"
	if err := store.Save(loaded); err != nil {
		t.Fatalf("Save language change: %v", err)
	}
	assertDiskOnlyV161Events(t, cfgPath)
	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.NotificationRules[string(notificationBackupWaitingAuthorization)]; len(got) != 1 || got[0] != "Bark_1" {
		t.Fatalf("reloaded default inherited auth rule = %#v, want [Bark_1]", got)
	}
	if got := reloaded.NotificationRules[string(notificationBackupStale)]; len(got) != 1 || got[0] != "Bark_1" {
		t.Fatalf("reloaded default inherited stale rule = %#v, want [Bark_1]", got)
	}

	// 2) Sparse pre-v1.6.1 config missing attention rules triggers migration write without persisting post-v1.6.1 events.
	sparsePath := filepath.Join(t.TempDir(), "notification_configs.json")
	sparseRaw := `{"schema_version":1,"config":{"enabled":true,"language":"zh-CN","telegram_configs":[],"email_configs":[],"wecom_configs":[],"bark_configs":[],"webhook_configs":[],"notification_rules":{"backup_failed":["Bark_1"]},"notification_templates":{"backup_failed":""}}}`
	if err := os.WriteFile(sparsePath, []byte(sparseRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	sparseStore := newNotificationConfigStore(sparsePath, nil)
	if _, err := sparseStore.Load(); err != nil {
		t.Fatalf("Load sparse config: %v", err)
	}
	assertDiskOnlyV161Events(t, sparsePath)

	// 3) Explicitly disabling waiting_authorization / backup_stale or setting custom templates IS persisted and restored across reloads.
	reloaded.NotificationRules[string(notificationBackupWaitingAuthorization)] = []string{}
	reloaded.NotificationTemplates[string(notificationBackupWaitingAuthorization)] = "Unlock within ${timeout}"
	reloaded.NotificationRules[string(notificationBackupStale)] = []string{}
	reloaded.NotificationTemplates[string(notificationBackupStale)] = "Overdue ${days_since_backup}/${stale_threshold_days}d"
	if err := store.Save(reloaded); err != nil {
		t.Fatalf("Save explicit customization: %v", err)
	}
	customReloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load explicit customization: %v", err)
	}
	if got, ok := customReloaded.NotificationRules[string(notificationBackupWaitingAuthorization)]; !ok || len(got) != 0 {
		t.Fatalf("explicitly disabled auth rule = (present=%v, %#v), want present empty slice", ok, got)
	}
	if got := customReloaded.NotificationTemplates[string(notificationBackupWaitingAuthorization)]; got != "Unlock within ${timeout}" {
		t.Fatalf("custom auth template = %q, want preserved custom template", got)
	}
	if got, ok := customReloaded.NotificationRules[string(notificationBackupStale)]; !ok || len(got) != 0 {
		t.Fatalf("explicitly disabled stale rule = (present=%v, %#v), want present empty slice", ok, got)
	}
	if got := customReloaded.NotificationTemplates[string(notificationBackupStale)]; got != "Overdue ${days_since_backup}/${stale_threshold_days}d" {
		t.Fatalf("custom stale template = %q, want preserved custom template", got)
	}

	// 4) Clearing parent backup_failed to [] must NOT lose an explicit [] disable on backup_stale or waiting_authorization.
	customReloaded.NotificationRules[string(notificationBackupFailed)] = []string{}
	if err := store.Save(customReloaded); err != nil {
		t.Fatalf("Save cleared backup_failed while post-v1.6.1 disabled: %v", err)
	}
	rawAfterParentCleared, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var envAfterClear notificationConfigEnvelope
	if err := json.Unmarshal(rawAfterParentCleared, &envAfterClear); err != nil {
		t.Fatal(err)
	}
	if got, ok := envAfterClear.Config.NotificationRules[string(notificationBackupStale)]; !ok || len(got) != 0 {
		t.Fatalf("explicit [] disable on backup_stale was lost on disk when backup_failed became []: present=%v val=%#v", ok, got)
	}
	if got, ok := envAfterClear.Config.NotificationRules[string(notificationBackupWaitingAuthorization)]; !ok || len(got) != 0 {
		t.Fatalf("explicit [] disable on backup_waiting_authorization was lost on disk when backup_failed became []: present=%v val=%#v", ok, got)
	}

	// 5) With backup_failed=[], customizing backup_stale to ["Bark_1"] and then clearing back to [] + empty template
	// restores v1.6.1-compatible disk state so downgrading works cleanly.
	resetPath := filepath.Join(t.TempDir(), "notification_configs.json")
	resetRaw := `{"schema_version":1,"config":{"enabled":true,"language":"zh-CN","telegram_configs":[],"email_configs":[],"wecom_configs":[],"bark_configs":[],"webhook_configs":[],"notification_rules":{"backup_failed":[],"backup_check_attention":[],"backup_history_attention":[]},"notification_templates":{"backup_failed":""}}}`
	if err := os.WriteFile(resetPath, []byte(resetRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	resetStore := newNotificationConfigStore(resetPath, nil)
	resetCfg, err := resetStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	resetCfg.NotificationRules[string(notificationBackupStale)] = []string{"Bark_1"}
	resetCfg.NotificationTemplates[string(notificationBackupStale)] = "custom"
	if err := resetStore.Save(resetCfg); err != nil {
		t.Fatal(err)
	}
	resetCfg.NotificationRules[string(notificationBackupStale)] = []string{}
	resetCfg.NotificationTemplates[string(notificationBackupStale)] = ""
	if err := resetStore.Save(resetCfg); err != nil {
		t.Fatal(err)
	}
	assertDiskOnlyV161Events(t, resetPath)
}

func TestCopyETATrackerStallRecoveryAndSnapshotFilter(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tracker := &copyETATracker{}
	if eta := tracker.estimate(t0, backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 100, TotalBytes: 1000}); eta != nil {
		t.Fatalf("first sample should return nil, got %d", *eta)
	}
	if eta := tracker.estimate(t0.Add(4*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 500, TotalBytes: 1000}); eta == nil || *eta <= 0 {
		t.Fatalf("expected positive ETA after warmup, got %v", eta)
	}
	// After a 21s stall, a +1 byte recovery sample must reset EMA and return nil (re-warmup) instead of reusing stale EMA.
	if eta := tracker.estimate(t0.Add(25*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 501, TotalBytes: 1000}); eta != nil {
		t.Fatalf("first sample after >15s stall must reset and return nil, got %d", *eta)
	}
	// 4s after recovery with no further bytes must still return nil (must not compute rate from pre-stall bytes).
	if eta := tracker.estimate(t0.Add(29*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 501, TotalBytes: 1000}); eta != nil {
		t.Fatalf("no byte delta after stall reset must return nil, got %d", *eta)
	}
	// Fresh byte progress after recovery produces a new ETA based on post-recovery throughput.
	if eta := tracker.estimate(t0.Add(30*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 751, TotalBytes: 1000}); eta == nil || *eta <= 0 {
		t.Fatalf("expected fresh ETA after post-stall warmup, got %v", eta)
	}
	// Backward clock jump resets cleanly.
	if eta := tracker.estimate(t0.Add(20*time.Second), backupstore.CopyReport{Phase: "copying", TotalsKnown: true, Bytes: 800, TotalBytes: 1000}); eta != nil {
		t.Fatalf("backward clock jump must reset and return nil, got %d", *eta)
	}

	etaVal := 42
	orig := &backupLocalProgress{Phase: "copying", Bytes: 500, TotalBytes: 1000, TotalsKnown: true, ETASeconds: &etaVal, UpdatedAt: t0}
	if fresh := snapshotLocalProgress(orig, t0.Add(5*time.Second), backupStateRunning); fresh == nil || fresh.ETASeconds == nil || *fresh.ETASeconds != 42 {
		t.Fatalf("fresh snapshot should preserve ETA: %#v", fresh)
	}
	if stale := snapshotLocalProgress(orig, t0.Add(20*time.Second), backupStateRunning); stale == nil || stale.ETASeconds != nil {
		t.Fatalf("stale snapshot (>15s) must hide ETA: %#v", stale)
	}
	if stopping := snapshotLocalProgress(orig, t0.Add(2*time.Second), backupStateStopping); stopping == nil || stopping.ETASeconds != nil {
		t.Fatalf("stopping snapshot must hide ETA: %#v", stopping)
	}
	if orig.ETASeconds == nil || *orig.ETASeconds != 42 {
		t.Fatalf("snapshotLocalProgress must not mutate shared original struct: %#v", orig)
	}
}

func TestWatchdogSkipsWaitingAuthNotificationWhenStopped(t *testing.T) {
	app := newApplication()
	app.paths.BackupBase = t.TempDir()
	app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute
	capture := &captureWaitingAuthNotifier{ch: make(chan notificationpkg.Message, 2)}
	mgr := newNotificationManager()
	defer mgr.Close()
	if err := mgr.AddNotifier(capture); err != nil {
		t.Fatalf("AddNotifier: %v", err)
	}
	mgr.SetRules(map[string][]string{string(notificationBackupWaitingAuthorization): {capture.GetName()}})
	app.replaceNotificationManager(mgr)

	udid := "TEST-AUTH-STOP-01"
	job := &backupJob{id: "job-auth-stop", udid: udid, stopAccepted: true}
	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Name: "Stop Phone", Connection: connectTypeNetwork}
	app.backupJobs[udid] = job
	app.mu.Unlock()

	script := filepath.Join(t.TempDir(), "fake-stop-auth.sh")
	body := "#!/bin/sh\nprintf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
		return newExecCmd(ctx, script)
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	dev := &device{UDID: udid, Name: "Stop Phone", Connection: connectTypeNetwork}
	_ = app.runBackupCommandOutcome(ctx, cancel, dev, job.id, t.TempDir())
	mgr.Close()
	capture.mu.Lock()
	count := len(capture.messages)
	capture.mu.Unlock()
	if count != 0 {
		t.Fatalf("expected 0 waiting_authorization notifications when stopAccepted=true, got %d", count)
	}
}
