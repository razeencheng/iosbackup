package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func captureAppLogs(t *testing.T, level logLevel) *lockedLogBuffer {
	t.Helper()
	prevLevel := currentLogLevel
	prevWriter := log.Writer()
	buf := &lockedLogBuffer{}
	currentLogLevel = level
	log.SetOutput(buf)
	t.Cleanup(func() {
		currentLogLevel = prevLevel
		log.SetOutput(prevWriter)
	})
	return buf
}

func TestParseBackupHandshakeDiagLineValidation(t *testing.T) {
	validLines := []string{
		"IOSBK_BACKUP_DIAG v=1 stage=lockdown_session domain=lockdown result=begin code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=lockdown_session domain=lockdown result=ok code=0 elapsed_ms=12",
		"IOSBK_BACKUP_DIAG v=1 stage=notification_proxy domain=np result=error code=-1 elapsed_ms=3",
		"IOSBK_BACKUP_DIAG v=1 stage=afc_init domain=afc result=ok code=0 elapsed_ms=4",
		"IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=8",
		"IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=ok code=0 elapsed_ms=1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 ssl_requested=1 elapsed_ms=10",
		"IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=2",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=error code=-5 elapsed_ms=30001",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=ok code=0 dl_major=400 dl_minor=0 elapsed_ms=0",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-6 dl_major=500 dl_minor=1 elapsed_ms=0",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-2 elapsed_ms=0",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_reply_send domain=dl result=error code=-3 elapsed_ms=2",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_ready_receive domain=dl result=error code=-5 elapsed_ms=30000",
		"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=0",
		"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_send domain=mb2 result=error code=-3 elapsed_ms=1",
		"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 elapsed_ms=15",
		"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=ok code=0 elapsed_ms=20",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=plist result=error code=-2 elapsed_ms=1",
	}
	for _, line := range validLines {
		if _, ok := parseBackupHandshakeDiagLine(line); !ok {
			t.Fatalf("expected valid diag line to parse: %q", line)
		}
	}

	invalidLines := []string{
		"IOSBK_BACKUP_DIAG",
		"IOSBK_BACKUP_DIAGx v=1 stage=service_connect domain=idevice result=ok code=0",
		"IOSBK_BACKUP_DIAG v=2 stage=service_connect domain=idevice result=ok code=0",
		"IOSBK_BACKUP_DIAG stage=service_connect domain=idevice result=ok code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=unknown_stage domain=idevice result=ok code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=unknown_domain result=ok code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=unknown code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 extra=1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 udid=CONTROL",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 code=-5",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect stage=service_tls domain=idevice result=ok code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 ssl_requested=2",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=ok code=0 dl_major=400",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=ok code=0 dl_minor=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 dl_major=400 dl_minor=0",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=-1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=0 elapsed_ms=1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=-1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=+5",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=99999999999999",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=-1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error broken_token",
	}
	for _, line := range invalidLines {
		if ev, ok := parseBackupHandshakeDiagLine(line); ok {
			t.Fatalf("expected invalid diag line to fail: %q -> %+v", line, ev)
		}
	}
}

func TestBackupHandshakeDiagnosticsAggregation(t *testing.T) {
	t.Run("non-fatal tls error then initial receive timeout", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		for _, line := range []string{
			"IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=8",
			"IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=ok code=0 elapsed_ms=1",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 ssl_requested=1 elapsed_ms=5",
			"IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=11",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=error code=-5 elapsed_ms=30001",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-5 ssl_requested=1 elapsed_ms=30020",
		} {
			if !d.observe(line, "STDERR") {
				t.Fatalf("expected STDERR diag line to be consumed: %s", line)
			}
		}
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=device_link_initial_receive domain=dl result=error code=-5 ssl_requested=1 tls_code=-4 elapsed_ms=30001"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("service_connect root error preferred over mobilebackup2_client_new wrapper", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=0 ssl_requested=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 ssl_requested=1 elapsed_ms=9", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-3 ssl_requested=1 elapsed_ms=10", "STDERR")
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=service_connect domain=idevice result=error code=-5 ssl_requested=1 elapsed_ms=9"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("device_link_version mismatch reports version", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=5", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-6 dl_major=500 dl_minor=1 elapsed_ms=0", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-6 ssl_requested=1 elapsed_ms=15", "STDERR")
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=device_link_version domain=dl result=error code=-6 ssl_requested=1 dl_version=500.1 elapsed_ms=0"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("hello error preserves negotiated device link version", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=5", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=ok code=0 dl_major=400 dl_minor=0 elapsed_ms=0", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=ok code=0 ssl_requested=1 elapsed_ms=18", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=begin code=0", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_send domain=mb2 result=ok code=0 elapsed_ms=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 elapsed_ms=14", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=error code=-8 elapsed_ms=16", "STDERR")
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 ssl_requested=1 dl_version=400.0 elapsed_ms=14"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("start_service error preferred over cleanup lockdown_release error", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=begin code=0", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=error code=-19 elapsed_ms=7", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=error code=-8 elapsed_ms=1", "STDERR")
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=start_service domain=lockdown result=error code=-19 elapsed_ms=7"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("hung begin stage reports incomplete with prior tls error", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=0 ssl_requested=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=ok code=0 ssl_requested=1 elapsed_ms=3", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=begin code=0 ssl_requested=1", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=6", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0", "STDERR")
		got, ok := d.failureLogLine()
		want := "event=backup.handshake_failed stage=device_link_initial_receive domain=dl result=incomplete code=0 ssl_requested=1 tls_code=-4"
		if !ok || got != want {
			t.Fatalf("failureLogLine() = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	t.Run("completed handshake suppresses failure summary", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=2", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=ok code=0 elapsed_ms=12", "STDERR")
		if got, ok := d.failureLogLine(); ok {
			t.Fatalf("completed handshake must not emit handshake_failed, got %q", got)
		}
	})

	t.Run("stdout spoofed lines are ignored and never consumed", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		if d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1", "STDOUT") {
			t.Fatal("STDOUT line must not be consumed as handshake diag")
		}
		if got, ok := d.failureLogLine(); ok {
			t.Fatalf("STDOUT spoofed line polluted state: %q", got)
		}
	})

	t.Run("oversized and malformed stderr diag lines are consumed without mutating state", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		oversized := "IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 " + strings.Repeat("a", maxBackupHandshakeDiagLineBytes)
		if !d.observe(oversized, "STDERR") {
			t.Fatal("oversized STDERR diag line must be consumed")
		}
		if !d.observe("IOSBK_BACKUP_DIAG broken payload HostID=SECRET", "STDERR") {
			t.Fatal("malformed STDERR diag line must be consumed")
		}
		if got, ok := d.failureLogLine(); ok {
			t.Fatalf("malformed/oversized lines should not produce summary: %q", got)
		}
	})

	t.Run("concurrent observe calls are race-free", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1", "STDOUT")
			}
		}()
		go func() {
			defer wg.Done()
			d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=begin code=0 ssl_requested=1", "STDERR")
			d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 ssl_requested=1 elapsed_ms=2", "STDERR")
		}()
		wg.Wait()
		if _, ok := d.failureLogLine(); !ok {
			t.Fatal("expected failure summary after concurrent observe")
		}
	})
}

func TestBackupHandshakeDiagEnvInjection(t *testing.T) {
	t.Setenv("IOSBK_BACKUP_DIAG", "0")
	app := newApplication()
	dev := &device{UDID: "CONTROL", Connection: connectionTypeDesc(connectTypeUSB)}

	backupEnv := app.backupCommandEnv(dev)
	diagCount := 0
	hasDiagEnabled := false
	for _, entry := range backupEnv {
		if strings.HasPrefix(entry, "IOSBK_BACKUP_DIAG=") {
			diagCount++
			if entry == "IOSBK_BACKUP_DIAG=1" {
				hasDiagEnabled = true
			}
		}
	}
	if diagCount != 1 || !hasDiagEnabled {
		t.Fatalf("backupCommandEnv must set single IOSBK_BACKUP_DIAG=1, got count=%d enabled=%v", diagCount, hasDiagEnabled)
	}

	// 非备份命令（如 ideviceinfo / idevicebackup2 info）绝不主动注入 IOSBK_BACKUP_DIAG=1。
	t.Setenv("IOSBK_BACKUP_DIAG", "")
	for _, tc := range []struct {
		bin  string
		args []string
	}{
		{cmdIdeviceInfo, []string{"-k", "DeviceName"}},
		{cmdIdevicebackup2, []string{"info", "/tmp"}},
	} {
		_, cancel, _, env := app.ideviceCommand(context.Background(), cmdKindShort, dev, nil, tc.bin, tc.args)
		if cancel != nil {
			cancel()
		}
		for _, entry := range env {
			if entry == "IOSBK_BACKUP_DIAG=1" {
				t.Fatalf("ideviceCommand(%s %v) must not inject IOSBK_BACKUP_DIAG=1", tc.bin, tc.args)
			}
		}
	}
}

func TestBackupHandshakeDiagDoesNotExtendWatchdogOrMutateActivity(t *testing.T) {
	logs := captureAppLogs(t, logLevelWarn)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = t.TempDir()
	cfg.BackupsRoot = t.TempDir()
	cfg.WiFiPowerAssertion = false
	cfg.BackupPreparationTimeout = 150 * time.Millisecond
	cfg.BackupInactivityTimeout = 150 * time.Millisecond
	cfg.BackupAuthorizationTimeout = 150 * time.Millisecond
	app := newApplicationWithRuntime(ctx, cfg)
	t.Cleanup(app.closeBackupIndex)
	app.devices["TEST-DEVICE"] = &device{UDID: "TEST-DEVICE", Name: "Test phone", IsOnline: true, BatteryLevel: 90, Connection: connectionTypeDesc(connectTypeNetwork)}
	app.configs["TEST-DEVICE"] = &backupConfig{UDID: "TEST-DEVICE", BackupDirectory: cfg.BackupsRoot}

	script := `trap 'exit 1' INT
printf 'IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=3\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0\n' >&2
for i in 1 2 3 4 5 6 7 8 9 10; do
printf 'IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0\n' >&2
sleep 0.04
done
printf 'Backup Successful.\n'
`
	app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
		return newExecCmd(ctx, "/bin/sh", "-c", script)
	}

	err := app.PerformBackup("TEST-DEVICE")
	if !errors.Is(err, errBackupStalled) {
		t.Fatalf("repeated IOSBK_BACKUP_DIAG lines extended watchdog: err=%v", err)
	}
	d := app.buildStatusSnapshot().Devices[0]
	if d.LastBackupErrorCode != "backup_stalled" {
		t.Fatalf("unexpected error code after stall: %+v", d)
	}

	out := logs.String()
	if strings.Count(out, "event=backup.handshake_failed") != 1 {
		t.Fatalf("expected exactly one handshake_failed warning, got logs:\n%s", out)
	}
	wantSubstr := "SYSTEM: [session="
	wantEvent := "event=backup.handshake_failed stage=device_link_initial_receive domain=dl result=incomplete code=0 ssl_requested=1 tls_code=-4"
	if !strings.Contains(out, wantSubstr) || !strings.Contains(out, wantEvent) {
		t.Fatalf("unexpected handshake_failed log format:\n%s", out)
	}
	if strings.Contains(out, "IOSBK_BACKUP_DIAG") {
		t.Fatalf("raw IOSBK_BACKUP_DIAG line leaked into logs:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "event=backup.handshake_failed") && strings.Contains(line, "TEST-DEVICE") {
			t.Fatalf("handshake_failed log leaked UDID: %s", line)
		}
	}
}

func TestBackupHandshakeDiagInterleavedWithActivityPreservesActivityState(t *testing.T) {
	now := time.Now()
	activity := &backupActivity{last: now, phase: "preparing"}
	handshake := newBackupHandshakeDiagnostics()

	feed := func(stream, line string, at time.Time) {
		if handshake.observe(line, stream) {
			return
		}
		activity.observe(line, stream, at)
	}

	feed("STDERR", "IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=2", now.Add(10*time.Millisecond))
	feed("STDERR", "IOSBK_ACTIVITY 1 waiting_authorization", now.Add(20*time.Millisecond))
	feed("STDERR", "IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0", now.Add(5*time.Second))
	feed("STDERR", "IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=error code=-5 elapsed_ms=30000", now.Add(10*time.Second))

	activity.mu.Lock()
	defer activity.mu.Unlock()
	if !activity.native || activity.sequence != 1 || activity.phase != "waiting_authorization" {
		t.Fatalf("activity state mutated by diag lines: native=%v seq=%d phase=%q", activity.native, activity.sequence, activity.phase)
	}
	if !activity.last.Equal(now.Add(20 * time.Millisecond)) {
		t.Fatalf("activity.last extended by diag lines: got %v, want %v", activity.last, now.Add(20*time.Millisecond))
	}
}

func TestBackupHandshakeDiagEndToEndScenarios(t *testing.T) {
	t.Run("handshake failure logs once at WARN without leaking udid or public error detail", func(t *testing.T) {
		logs := captureAppLogs(t, logLevelWarn)
		app := newBackupControlTestApp(t)
		app.backupJobRecords = openJobTestStore(t, t.TempDir(), defaultBackupJobLimits())
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, "/bin/sh", "-c", `printf 'IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=5\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=7\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=error code=-5 elapsed_ms=30001\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-5 ssl_requested=1 elapsed_ms=30015\n' >&2
printf 'ERROR: Could not initialize mobilebackup2 client, error code -5\n' >&2
exit 255`)
		}

		err := app.PerformBackup("CONTROL")
		if err == nil {
			t.Fatal("expected backup failure")
		}
		if strings.Contains(err.Error(), "IOSBK_BACKUP_DIAG") || strings.Contains(err.Error(), "handshake_failed") {
			t.Fatalf("public error must not carry handshake diag: %v", err)
		}
		d := app.buildStatusSnapshot().Devices[0]
		if d.LastBackupErrorCode != "backup_failed" {
			t.Fatalf("got LastBackupErrorCode=%q, want backup_failed", d.LastBackupErrorCode)
		}
		out := logs.String()
		if strings.Count(out, "event=backup.handshake_failed") != 1 {
			t.Fatalf("expected exactly one handshake_failed event, got:\n%s", out)
		}
		want := "event=backup.handshake_failed stage=device_link_initial_receive domain=dl result=error code=-5 ssl_requested=1 tls_code=-4 elapsed_ms=30001"
		if !strings.Contains(out, want) {
			t.Fatalf("missing expected summary %q in:\n%s", want, out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "event=backup.handshake_failed") {
				if !strings.Contains(line, "WARN SYSTEM:") || strings.Contains(line, "CONTROL") {
					t.Fatalf("handshake_failed line must use WARN SYSTEM without UDID: %s", line)
				}
			}
		}
	})

	t.Run("mixed with ErrorCode 208 and -256 preserves device_locked classification", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			script        string
			wantDiagCount int
		}{
			{
				name: "error 208 after handshake ok suppresses handshake_failed",
				script: `printf 'IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=ok code=0 elapsed_ms=10\n' >&2
printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\n'
exit 48`,
				wantDiagCount: 0,
			},
			{
				name: "unknown -256 in waiting_authorization after handshake ok stays device_locked",
				script: `printf 'IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=ok code=0 elapsed_ms=10\n' >&2
printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`,
				wantDiagCount: 0,
			},
			{
				name: "error 208 alongside handshake failure still reports device_locked",
				script: `printf 'IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 elapsed_ms=10\n' >&2
printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\n'
exit 48`,
				wantDiagCount: 1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logs := captureAppLogs(t, logLevelWarn)
				app := newBackupControlTestApp(t)
				app.backupJobRecords = openJobTestStore(t, t.TempDir(), defaultBackupJobLimits())
				app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
					return newExecCmd(ctx, "/bin/sh", "-c", tc.script)
				}
				err := app.PerformBackup("CONTROL")
				if err == nil {
					t.Fatal("expected device locked error")
				}
				if got := app.buildStatusSnapshot().Devices[0].LastBackupErrorCode; got != "device_locked" {
					t.Fatalf("LastBackupErrorCode = %q, want device_locked", got)
				}
				if got := strings.Count(logs.String(), "event=backup.handshake_failed"); got != tc.wantDiagCount {
					t.Fatalf("handshake_failed count = %d, want %d; logs:\n%s", got, tc.wantDiagCount, logs.String())
				}
			})
		}
	})

	t.Run("successful completion suppresses handshake_failed even with non-fatal tls warning", func(t *testing.T) {
		logs := captureAppLogs(t, logLevelWarn)
		app := newBackupControlTestApp(t)
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, "/bin/sh", "-c", `printf 'IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=2\n' >&2
printf 'Backup Successful.\n'`)
		}
		if err := app.PerformBackup("CONTROL"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(logs.String(), "event=backup.handshake_failed") {
			t.Fatalf("successful backup must not emit handshake_failed:\n%s", logs.String())
		}
	})

	t.Run("explicit user stop suppresses handshake_failed", func(t *testing.T) {
		logs := captureAppLogs(t, logLevelWarn)
		app := newBackupControlTestApp(t)
		app.hub = newEventHub()
		updates := app.hub.Subscribe()
		defer app.hub.Unsubscribe(updates)
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, "/bin/sh", "-c", `trap 'exit 1' INT
printf 'IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=begin code=0\n' >&2
printf 'IOSBK_ACTIVITY 1 waiting_device\n' >&2
while :; do sleep 0.05; done`)
		}
		job, err := app.beginBackupJob("CONTROL", connectionTypeDesc(connectTypeUSB), "", false)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- app.runBackupJob(job) }()
		t.Cleanup(func() { job.cancel(context.Canceled) })
		deadline := time.After(5 * time.Second)
		ready := false
		for !ready {
			select {
			case data := <-updates:
				var snap statusSnapshot
				if err := json.Unmarshal(data, &snap); err != nil {
					t.Fatal(err)
				}
				ready = len(snap.Devices) > 0 && snap.Devices[0].BackupProgress != nil && snap.Devices[0].BackupProgress.Phase == "waiting_device"
			case <-deadline:
				t.Fatal("tool did not become ready")
			}
		}
		if err := app.stopBackup("CONTROL", job.id); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-result:
			if !errors.Is(err, errBackupStoppedByUser) {
				t.Fatalf("expected errBackupStoppedByUser, got %v", err)
			}
		case <-deadline:
			t.Fatal("stopped process did not exit")
		}
		if strings.Contains(logs.String(), "event=backup.handshake_failed") {
			t.Fatalf("user-stopped backup must not emit handshake_failed:\n%s", logs.String())
		}
	})

	t.Run("spoofed stdout diag and malformed stderr diag never leak or emit invalid events", func(t *testing.T) {
		logs := captureAppLogs(t, logLevelInfo)
		app := newBackupControlTestApp(t)
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, "/bin/sh", "-c", `printf 'IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1\n'
printf 'IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 secret=SECRET_ESCROW_BAG_12345\n' >&2
printf 'IOSBK_BACKUP_DIAG %0600d SECRET_OVERSIZED_HOSTID\n' 1 >&2
exit 1`)
		}
		if err := app.PerformBackup("CONTROL"); err == nil {
			t.Fatal("expected failure")
		}
		out := logs.String()
		if strings.Contains(out, "event=backup.handshake_failed") {
			t.Fatalf("spoofed/malformed diag must not emit handshake_failed:\n%s", out)
		}
		if strings.Contains(out, "SECRET_ESCROW_BAG_12345") || strings.Contains(out, "SECRET_OVERSIZED_HOSTID") {
			t.Fatalf("malformed STDERR diag payload leaked into logs:\n%s", out)
		}
	})
}
