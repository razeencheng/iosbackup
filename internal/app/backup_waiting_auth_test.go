package app

import (
	"context"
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
	// In-memory rule migration must still inherit backup_failed for backup_waiting_authorization.
	if got := loaded.NotificationRules[string(notificationBackupWaitingAuthorization)]; len(got) != 1 || got[0] != "Bark_1" {
		t.Fatalf("in-memory migrated rule = %#v, want [Bark_1]", got)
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
