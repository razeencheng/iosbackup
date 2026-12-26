package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	notificationpkg "iosbackup/internal/notification"
	"iosbackup/internal/persistence"
)

type captureStaleNotifier struct {
	name string
	msgs chan notificationpkg.Message
}

func (n *captureStaleNotifier) Send(m *notificationpkg.Message) error {
	n.msgs <- notificationpkg.CloneMessage(*m)
	return nil
}
func (n *captureStaleNotifier) GetName() string { return n.name }
func (n *captureStaleNotifier) IsEnabled() bool { return true }
func (n *captureStaleNotifier) Validate() error { return nil }

func newSLATestApp(t *testing.T) (*application, *captureStaleNotifier) {
	t.Helper()
	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = t.TempDir()
	cfg.BackupsRoot = t.TempDir()
	app := newApplicationWithRuntime(context.Background(), cfg)
	app.hub = newEventHub()
	mgr := newNotificationManager()
	t.Cleanup(mgr.Close)
	capture := &captureStaleNotifier{name: "Bark_test", msgs: make(chan notificationpkg.Message, 16)}
	if err := mgr.AddNotifier(capture); err != nil {
		t.Fatal(err)
	}
	mgr.SetRules(map[string][]string{
		string(notificationBackupStale): {capture.GetName()},
	})
	app.replaceNotificationManager(mgr)
	return app, capture
}

func TestSLAStoreIsolationPreservesV161BackupConfigsJSON(t *testing.T) {
	app, _ := newSLATestApp(t)
	udid := "SLA-UDID-01"
	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Name: "Test Phone"}
	app.mu.Unlock()

	// 1. Save schedule + stale_alert_days=7 via /api/save-config/{udid}
	req := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"auto_backup_enabled":true,"backup_interval":24,"stale_alert_days":7}`))
	rr := httptest.NewRecorder()
	app.handleSaveConfig(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("save-config with stale_alert_days=7: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// backup_configs.json MUST NOT contain stale_alert_days (100% v1.6.1 rollback safe)
	rawCfg, err := os.ReadFile(app.paths.BackupConfigFile)
	if err != nil {
		t.Fatalf("read backup_configs.json: %v", err)
	}
	if strings.Contains(string(rawCfg), "stale_alert_days") {
		t.Fatalf("backup_configs.json must never contain stale_alert_days: %s", string(rawCfg))
	}

	// sla_alerts.json MUST exist under ConfigsRoot with 0600 mode and persist stale_alert_days=7
	slaPath := filepath.Join(app.paths.ConfigsRoot, "sla_alerts.json")
	info, err := os.Stat(slaPath)
	if err != nil {
		t.Fatalf("stat sla_alerts.json: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("sla_alerts.json perm = %o, want 0600", info.Mode().Perm())
	}
	if got := app.slaStore.StaleAlertDays(udid); got != 7 {
		t.Fatalf("StaleAlertDays = %d, want 7", got)
	}

	// 2. Partial update omitting stale_alert_days MUST preserve existing 7
	req2 := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"backup_interval":720}`))
	rr2 := httptest.NewRecorder()
	app.handleSaveConfig(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("partial save-config without stale_alert_days: status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	if got := app.slaStore.StaleAlertDays(udid); got != 7 {
		t.Fatalf("omitting stale_alert_days should preserve 7, got %d", got)
	}

	// 3. Explicit stale_alert_days=0 MUST disable it
	req3 := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"stale_alert_days":0}`))
	rr3 := httptest.NewRecorder()
	app.handleSaveConfig(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("explicit stale_alert_days=0: status=%d body=%s", rr3.Code, rr3.Body.String())
	}
	if got := app.slaStore.StaleAlertDays(udid); got != 0 {
		t.Fatalf("explicit 0 should disable stale_alert_days, got %d", got)
	}

	// 4. Invalid values must be rejected with 400
	for _, body := range []string{
		`{"stale_alert_days":-1}`,
		`{"stale_alert_days":366}`,
		`{"stale_alert_days":null}`,
		`{"stale_alert_days":"7"}`,
		`{"stale_alert_days":7.5}`,
	} {
		badReq := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(body))
		badRR := httptest.NewRecorder()
		app.handleSaveConfig(badRR, badReq)
		if badRR.Code != http.StatusBadRequest {
			t.Fatalf("payload %s: status=%d, want 400 (body=%s)", body, badRR.Code, badRR.Body.String())
		}
	}
}

func TestSLAEvaluateOfflineDeviceRestartCooldownAndBackupReset(t *testing.T) {
	app, capture := newSLATestApp(t)
	udid := "SLA-OFFLINE-01"
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	app.mu.Lock()
	// Device is completely offline (not present in app.devices or IsOnline=false)
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Family Phone",
		AutoBackupEnabled: true,
		LastBackup:        t0,
		BackupDirectory:   app.paths.BackupsRoot,
	}
	app.mu.Unlock()
	if err := app.slaStore.SetStaleAlertDays(udid, 7, t0); err != nil {
		t.Fatal(err)
	}

	// Day 6: not stale yet
	app.evaluateBackupStaleAlerts(t0.Add(6 * 24 * time.Hour))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("unexpected alert before threshold: %#v", msg)
	default:
	}

	// Day 8: offline device MUST trigger backup_stale
	day8 := t0.Add(8 * 24 * time.Hour)
	app.evaluateBackupStaleAlerts(day8)
	select {
	case msg := <-capture.msgs:
		if msg.Type != notificationBackupStale {
			t.Fatalf("type = %q, want %q", msg.Type, notificationBackupStale)
		}
		if msg.Params["days_since_backup"] != "8" || msg.Params["stale_threshold_days"] != "7" {
			t.Fatalf("unexpected params: %#v", msg.Params)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected backup_stale notification for offline device")
	}

	// Simulate restart: load fresh slaAlertStore from disk; evaluating 2h later MUST suppress due to 24h cooldown!
	restartedStore := newSLAAlertStore(app.paths.SLAAlertsFile)
	if err := restartedStore.Load(); err != nil {
		t.Fatalf("reload sla_alerts.json: %v", err)
	}
	app.slaStore = restartedStore
	app.evaluateBackupStaleAlerts(day8.Add(2 * time.Hour))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("duplicate alert within 24h after restart: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// After 24h cooldown (Day 9): 2nd reminder fires
	day9 := day8.Add(24 * time.Hour)
	app.evaluateBackupStaleAlerts(day9)
	select {
	case msg := <-capture.msgs:
		if msg.Params["days_since_backup"] != "9" {
			t.Fatalf("2nd reminder days_since_backup = %q, want 9", msg.Params["days_since_backup"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected 2nd backup_stale reminder after 24h cooldown")
	}

	// Successful backup updates LastBackup & resets cooldown
	backupDone := day9.Add(1 * time.Hour)
	app.mu.Lock()
	app.configs[udid].LastBackup = backupDone
	app.mu.Unlock()
	app.resetBackupStaleCooldown(udid, backupDone)

	// Next evaluation right after backup must not alert
	app.evaluateBackupStaleAlerts(backupDone.Add(1 * time.Hour))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("unexpected alert after backup succeeded: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// 7 days after the new backup -> alerts again cleanly (cooldown was reset!)
	app.evaluateBackupStaleAlerts(backupDone.Add(7 * 24 * time.Hour))
	select {
	case msg := <-capture.msgs:
		if msg.Params["days_since_backup"] != "7" {
			t.Fatalf("post-reset alert days_since_backup = %q, want 7", msg.Params["days_since_backup"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected alert 7 days after reset backup")
	}
}

func TestSLANewDeviceGracePeriodRemovedAndPauseResumeSemantics(t *testing.T) {
	app, capture := newSLATestApp(t)
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

	removedAt := now.Add(-1 * time.Hour)
	app.mu.Lock()
	// 1. Brand-new device with zero LastBackup
	app.configs["NEW-DEV"] = &backupConfig{UDID: "NEW-DEV", Name: "New Phone", AutoBackupEnabled: true}
	// 2. Removed device (must never alert)
	app.configs["REM-DEV"] = &backupConfig{UDID: "REM-DEV", Name: "Removed Phone", AutoBackupEnabled: true, LastBackup: now.Add(-30 * 24 * time.Hour), RemovedAt: &removedAt}
	// 3. Removal-pending device (must never alert)
	app.configs["PEND-DEV"] = &backupConfig{UDID: "PEND-DEV", Name: "Pending Phone", AutoBackupEnabled: true, LastBackup: now.Add(-30 * 24 * time.Hour)}
	app.deviceRemovalPending["PEND-DEV"] = true
	// 4. Device with old backup that is currently held/paused
	app.configs["HELD-DEV"] = &backupConfig{UDID: "HELD-DEV", Name: "Held Phone", AutoBackupEnabled: true, LastBackup: now.Add(-20 * 24 * time.Hour)}
	app.backupHolds["HELD-DEV"] = backupHold{Held: true}
	// 5. Device currently in startup sealing recovery (must defer until sealing finishes)
	app.configs["SEAL-DEV"] = &backupConfig{UDID: "SEAL-DEV", Name: "Sealing Phone", AutoBackupEnabled: true, LastBackup: now.Add(-20 * 24 * time.Hour)}
	app.sealingInProgress["SEAL-DEV"] = true
	app.mu.Unlock()

	for _, id := range []string{"NEW-DEV", "REM-DEV", "PEND-DEV", "HELD-DEV", "SEAL-DEV"} {
		if err := app.slaStore.SetStaleAlertDays(id, 7, now); err != nil {
			t.Fatal(err)
		}
	}

	// First evaluation at t=now: NONE should alert!
	// NEW-DEV records first_observed_at=now; HELD-DEV records paused=true.
	app.evaluateBackupStaleAlerts(now)
	select {
	case msg := <-capture.msgs:
		t.Fatalf("unexpected alert on initial observation/paused/removed/sealing devices: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// Verify NEW-DEV persisted first_observed_at across restart
	reloaded := newSLAAlertStore(app.paths.SLAAlertsFile)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	app.slaStore = reloaded

	// At Day 6: still in grace period -> no alerts
	app.evaluateBackupStaleAlerts(now.Add(6 * 24 * time.Hour))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("unexpected alert at day 6 for NEW-DEV: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// Resume HELD-DEV at Day 6: must restart timer from Day 6 (NO immediate false alert!)
	day6 := now.Add(6 * 24 * time.Hour)
	app.mu.Lock()
	delete(app.backupHolds, "HELD-DEV")
	app.mu.Unlock()
	app.evaluateBackupStaleAlerts(day6)
	select {
	case msg := <-capture.msgs:
		t.Fatalf("resuming HELD-DEV must restart timer instead of alerting immediately: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// At Day 7: ONLY NEW-DEV alerts (HELD-DEV only resumed 1 day ago!)
	app.evaluateBackupStaleAlerts(now.Add(7 * 24 * time.Hour))
	select {
	case msg := <-capture.msgs:
		if msg.DeviceUDID != "NEW-DEV" {
			t.Fatalf("expected only NEW-DEV alert at day 7, got %q", msg.DeviceUDID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected NEW-DEV alert after 7d grace period")
	}

	// At Day 13 (7 days after HELD-DEV resumed on Day 6): HELD-DEV alerts!
	app.evaluateBackupStaleAlerts(day6.Add(7 * 24 * time.Hour))
	gotHeld := false
	deadline := time.After(2 * time.Second)
	for !gotHeld {
		select {
		case msg := <-capture.msgs:
			if msg.DeviceUDID == "HELD-DEV" {
				gotHeld = true
			}
			if msg.DeviceUDID == "REM-DEV" || msg.DeviceUDID == "PEND-DEV" || msg.DeviceUDID == "SEAL-DEV" {
				t.Fatalf("forbidden alert for device %q", msg.DeviceUDID)
			}
		case <-deadline:
			t.Fatal("expected HELD-DEV alert 7 days after resume")
		}
	}
}

func TestSLALockOrderNeverHoldsAppMuDuringDiskIO(t *testing.T) {
	app, _ := newSLATestApp(t)
	udid := "LOCK-ORDER-UDID"
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	writes := 0
	app.slaStore.writeAtomic = func(path string, data []byte, perm os.FileMode) error {
		// Acquiring app.mu.Lock() here would immediately deadlock if any caller held app.mu (R or W) during disk I/O!
		app.mu.Lock()
		app.mu.Unlock()
		writes++
		return persistence.WriteFileAtomic(path, data, perm)
	}

	app.mu.Lock()
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Lock Test Phone",
		AutoBackupEnabled: true,
		LastBackup:        now.Add(-10 * 24 * time.Hour),
		BackupDirectory:   app.paths.BackupsRoot,
	}
	app.mu.Unlock()

	if err := app.slaStore.SetStaleAlertDays(udid, 7, now); err != nil {
		t.Fatal(err)
	}
	app.evaluateBackupStaleAlerts(now)
	app.resetBackupStaleCooldown(udid, now.Add(time.Hour))

	if writes < 3 {
		t.Fatalf("expected at least 3 atomic SLA disk writes without holding app.mu, got %d", writes)
	}

	// Verify status snapshot includes stale_alert_days without lock inversion
	snap := app.buildStatusSnapshot()
	if _, err := json.Marshal(snap); err != nil {
		t.Fatalf("marshal status snapshot: %v", err)
	}
}

func TestSLATransactionalSaveRollsBackConfigOnSLAFailure(t *testing.T) {
	app, _ := newSLATestApp(t)
	udid := "TX-UDID"
	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Name: "TX Phone"}
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "TX Phone",
		StartTime:         "18:00",
		EndTime:           "06:00",
		BackupInterval:    24,
		MinBatteryLevel:   20,
		BackupDirectory:   app.paths.BackupsRoot,
		AutoBackupEnabled: false,
	}
	app.mu.Unlock()
	if err := app.configStore.Put(*app.configs[udid]); err != nil {
		t.Fatal(err)
	}

	app.slaStore.writeAtomic = func(string, []byte, os.FileMode) error {
		return os.ErrPermission
	}
	req := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"auto_backup_enabled":true,"stale_alert_days":7}`))
	rr := httptest.NewRecorder()
	app.handleSaveConfig(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on SLA write failure, got %d (%s)", rr.Code, rr.Body.String())
	}
	app.mu.RLock()
	autoMem := app.configs[udid].AutoBackupEnabled
	app.mu.RUnlock()
	if autoMem {
		t.Fatal("in-memory AutoBackupEnabled must not be published when SLA write failed")
	}
	diskCfgs, err := newBackupConfigStore(app.paths.BackupConfigFile, []string{app.paths.BackupsRoot}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if diskCfgs[udid].AutoBackupEnabled {
		t.Fatal("on-disk backup_configs.json must be rolled back when SLA write failed")
	}
}

func TestSLALoadFailureRefusesOverwrite(t *testing.T) {
	app, _ := newSLATestApp(t)
	udid := "FUTURE-SCHEMA-UDID"
	v2Raw := `{"schema_version":2,"devices":{"OTHER":{"stale_alert_days":14}}}`
	if err := os.WriteFile(app.paths.SLAAlertsFile, []byte(v2Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.loadSLAAlerts(); err == nil {
		t.Fatal("expected Load() error on schema_version 2")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"auto_backup_enabled":true,"stale_alert_days":0}`))
	rr := httptest.NewRecorder()
	app.handleSaveConfig(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 refusing overwrite after SLA load failure, got %d", rr.Code)
	}
	afterRaw, err := os.ReadFile(app.paths.SLAAlertsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRaw) != v2Raw {
		t.Fatalf("schema v2 sla_alerts.json was overwritten!\ngot:  %s\nwant: %s", string(afterRaw), v2Raw)
	}
}

func TestSLANoDeliveryTargetsDoesNotConsumeCooldown(t *testing.T) {
	app, capture := newSLATestApp(t)
	udid := "NODELIVER-UDID"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	app.mu.Lock()
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Quiet Phone",
		AutoBackupEnabled: true,
		LastBackup:        t0,
		BackupDirectory:   app.paths.BackupsRoot,
	}
	app.mu.Unlock()
	if err := app.slaStore.SetStaleAlertDays(udid, 7, t0); err != nil {
		t.Fatal(err)
	}

	// Disable notification manager -> evaluating on Day 8 must NOT consume 24h cooldown
	app.notificationManagerSnapshot().Disable()
	day8 := t0.Add(8 * 24 * time.Hour)
	app.evaluateBackupStaleAlerts(day8)
	select {
	case msg := <-capture.msgs:
		t.Fatalf("unexpected alert while notifications disabled: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// Re-enable notifications 1 hour later -> alert fires immediately without waiting 24h
	app.notificationManagerSnapshot().Enable()
	app.evaluateBackupStaleAlerts(day8.Add(1 * time.Hour))
	select {
	case msg := <-capture.msgs:
		if msg.DeviceUDID != udid {
			t.Fatalf("unexpected udid %q", msg.DeviceUDID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected immediate alert after re-enabling notifications")
	}
}

func TestSLARaisingThresholdPreservesCooldown(t *testing.T) {
	app, capture := newSLATestApp(t)
	udid := "THRESH-UDID"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	app.mu.Lock()
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Threshold Phone",
		AutoBackupEnabled: true,
		LastBackup:        t0,
		BackupDirectory:   app.paths.BackupsRoot,
	}
	app.mu.Unlock()
	if err := app.slaStore.SetStaleAlertDays(udid, 7, t0); err != nil {
		t.Fatal(err)
	}

	day8 := t0.Add(8 * 24 * time.Hour)
	app.evaluateBackupStaleAlerts(day8)
	select {
	case <-capture.msgs:
	case <-time.After(2 * time.Second):
		t.Fatal("expected initial alert at day 8 with 7d threshold")
	}

	// Raise to 10d and evaluate, then lower back to 7d 2 minutes later -> still within 24h cooldown
	if err := app.slaStore.SetStaleAlertDays(udid, 10, day8.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	app.evaluateBackupStaleAlerts(day8.Add(time.Minute))
	if err := app.slaStore.SetStaleAlertDays(udid, 7, day8.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	app.evaluateBackupStaleAlerts(day8.Add(2 * time.Minute))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("toggling threshold 7->10->7 bypassed 24h cooldown: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSLAPauseResumeBetweenTicksAndReportedDaysSinceBackup(t *testing.T) {
	app, capture := newSLATestApp(t)
	udid := "PAUSE-BETWEEN-TICKS"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	day10 := t0.Add(10 * 24 * time.Hour)

	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Name: "Pause Phone"}
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Pause Phone",
		StartTime:         "18:00",
		EndTime:           "06:00",
		BackupInterval:    24,
		MinBatteryLevel:   20,
		BackupDirectory:   app.paths.BackupsRoot,
		AutoBackupEnabled: true,
		LastBackup:        t0,
	}
	app.mu.Unlock()
	if err := app.configStore.Put(*app.configs[udid]); err != nil {
		t.Fatal(err)
	}
	if err := app.slaStore.SetStaleAlertDays(udid, 7, t0); err != nil {
		t.Fatal(err)
	}

	// Disable and re-enable via handleSaveConfig WITHOUT any intermediate scheduler evaluation
	reqOff := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"auto_backup_enabled":false}`))
	rrOff := httptest.NewRecorder()
	app.handleSaveConfig(rrOff, reqOff)
	if rrOff.Code != http.StatusOK {
		t.Fatalf("disable auto backup: %d %s", rrOff.Code, rrOff.Body.String())
	}

	// Manually set resume clock to day10 by syncing active state via UpdatePolicyAndActiveState at day10
	reqOn := httptest.NewRequest(http.MethodPost, "/api/save-config/"+udid, bytes.NewBufferString(`{"auto_backup_enabled":true}`))
	rrOn := httptest.NewRecorder()
	app.handleSaveConfig(rrOn, reqOn)
	if rrOn.Code != http.StatusOK {
		t.Fatalf("re-enable auto backup: %d %s", rrOn.Code, rrOn.Body.String())
	}
	// Reset FirstObservedAt to deterministic day10 via pause+resume at day10
	if err := app.slaStore.SyncActiveState(udid, false, day10); err != nil {
		t.Fatal(err)
	}
	if err := app.slaStore.SyncActiveState(udid, true, day10); err != nil {
		t.Fatal(err)
	}

	// Evaluating 1 minute after resume MUST NOT fire immediately
	app.evaluateBackupStaleAlerts(day10.Add(time.Minute))
	select {
	case msg := <-capture.msgs:
		t.Fatalf("immediate alert after pause/resume between ticks: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// Evaluating 7 days after resume (day 17 since last backup): fires AND reports actual 17 days since last backup!
	app.evaluateBackupStaleAlerts(day10.Add(7 * 24 * time.Hour))
	select {
	case msg := <-capture.msgs:
		if msg.Params["days_since_backup"] != "17" {
			t.Fatalf("days_since_backup = %q, want 17 (actual days since LastBackup)", msg.Params["days_since_backup"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected alert 7 days after resume")
	}
}

func TestSLAMonotonicLastKnownBackupAtPreventsStaleSnapshotRegression(t *testing.T) {
	app, capture := newSLATestApp(t)
	udid := "MONOTONIC-UDID"
	oldBackup := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	recentBackup := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	app.mu.Lock()
	app.configs[udid] = &backupConfig{
		UDID:              udid,
		Name:              "Monotonic Phone",
		AutoBackupEnabled: true,
		LastBackup:        oldBackup, // stale backup_configs.json snapshot after metadata save failure
		BackupDirectory:   app.paths.BackupsRoot,
	}
	app.mu.Unlock()
	if err := app.slaStore.SetStaleAlertDays(udid, 7, oldBackup); err != nil {
		t.Fatal(err)
	}
	app.resetBackupStaleCooldown(udid, recentBackup)

	// Reload store (simulating restart) and evaluate against old LastBackup in backup_configs.json
	reloaded := newSLAAlertStore(app.paths.SLAAlertsFile)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	app.slaStore = reloaded
	app.evaluateBackupStaleAlerts(now)
	select {
	case msg := <-capture.msgs:
		t.Fatalf("stale backup_configs.json regressed LastKnownBackupAt and triggered false alert: %#v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSLAIndexTemplateRendersStaleAlertDaysAndCustom720hInterval(t *testing.T) {
	html := renderIndex(t, homePayload{
		Locale:   "en",
		Timezone: "Asia/Shanghai",
		Devices: []*device{
			{UDID: "DEV-DEFAULT", Name: "Default Phone", IsOnline: true},
			{UDID: "DEV-720H", Name: "Monthly Phone", IsOnline: true},
		},
		Configs: map[string]*backupConfig{
			"DEV-DEFAULT": {UDID: "DEV-DEFAULT", BackupInterval: 24, StartTime: "18:00", EndTime: "06:00", MinBatteryLevel: 20},
			"DEV-720H":    {UDID: "DEV-720H", BackupInterval: 720, StartTime: "18:00", EndTime: "06:00", MinBatteryLevel: 20},
		},
		StaleAlertDays: map[string]int{
			"DEV-720H": 35,
		},
	})
	if !strings.Contains(html, `value="0" id="staleAlertDays-DEV-DEFAULT"`) {
		t.Fatalf("expected default stale_alert_days=0 for DEV-DEFAULT")
	}
	if !strings.Contains(html, `value="35" id="staleAlertDays-DEV-720H"`) {
		t.Fatalf("expected configured stale_alert_days=35 for DEV-720H")
	}
	if !strings.Contains(html, `<option value="720" selected data-custom-hours="720">Every 720 hours</option>`) {
		t.Fatalf("expected non-preset 720h backup interval option to be preserved in select")
	}
}
