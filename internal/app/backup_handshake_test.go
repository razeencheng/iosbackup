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
		"IOSBK_BACKUP_DIAG v=1 stage=notification_proxy domain=lockdown result=error code=-256 elapsed_ms=3",
		"IOSBK_BACKUP_DIAG v=1 stage=afc_init domain=afc result=ok code=0 elapsed_ms=4",
		"IOSBK_BACKUP_DIAG v=1 stage=afc_init domain=lockdown result=error code=-256 elapsed_ms=4",
		"IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=8",
		"IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=begin code=0",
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
		"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=afc result=ok code=0",
		"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=plist result=error code=-2 elapsed_ms=1",
		"IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=0 elapsed_ms=1",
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
			"IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=begin code=0",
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

	t.Run("device_link_version mismatch reports version as primary error", func(t *testing.T) {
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

	t.Run("non-fatal device_link_version -2 does not mask subsequent ready timeout, ready hang, or hello failure", func(t *testing.T) {
		// Case 1: followed by device_link_ready_receive timeout (-5)
		d1 := newBackupHandshakeDiagnostics()
		for _, line := range []string{
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_initial_receive domain=dl result=ok code=0 elapsed_ms=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-2 elapsed_ms=0",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_reply_send domain=dl result=ok code=0 elapsed_ms=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_ready_receive domain=dl result=begin code=0",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_ready_receive domain=dl result=error code=-5 elapsed_ms=30001",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-5 ssl_requested=1 elapsed_ms=30010",
		} {
			d1.observe(line, "STDERR")
		}
		got1, ok1 := d1.failureLogLine()
		want1 := "event=backup.handshake_failed stage=device_link_ready_receive domain=dl result=error code=-5 ssl_requested=1 elapsed_ms=30001"
		if !ok1 || got1 != want1 {
			t.Fatalf("ready timeout after non-UINT version: got (%q, %v), want (%q, true)", got1, ok1, want1)
		}

		// Case 2: followed by device_link_ready_receive hang (incomplete)
		d2 := newBackupHandshakeDiagnostics()
		for _, line := range []string{
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-2 elapsed_ms=0",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_reply_send domain=dl result=ok code=0 elapsed_ms=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_ready_receive domain=dl result=begin code=0",
		} {
			d2.observe(line, "STDERR")
		}
		got2, ok2 := d2.failureLogLine()
		want2 := "event=backup.handshake_failed stage=device_link_ready_receive domain=dl result=incomplete code=0 ssl_requested=1"
		if !ok2 || got2 != want2 {
			t.Fatalf("ready hang after non-UINT version: got (%q, %v), want (%q, true)", got2, ok2, want2)
		}

		// Case 3: followed by mobilebackup2_hello_receive failure (-8)
		d3 := newBackupHandshakeDiagnostics()
		for _, line := range []string{
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_version domain=dl result=error code=-2 elapsed_ms=0",
			"IOSBK_BACKUP_DIAG v=1 stage=device_link_ready_receive domain=dl result=ok code=0 elapsed_ms=2",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=ok code=0 ssl_requested=1 elapsed_ms=5",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=begin code=0",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 elapsed_ms=12",
			"IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=error code=-8 elapsed_ms=14",
		} {
			d3.observe(line, "STDERR")
		}
		got3, ok3 := d3.failureLogLine()
		want3 := "event=backup.handshake_failed stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8 ssl_requested=1 elapsed_ms=12"
		if !ok3 || got3 != want3 {
			t.Fatalf("hello error after non-UINT version: got (%q, %v), want (%q, true)", got3, ok3, want3)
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

	t.Run("lockdown_release hang is reported as incomplete, while start_service error still takes precedence", func(t *testing.T) {
		dHang := newBackupHandshakeDiagnostics()
		dHang.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=begin code=0", "STDERR")
		dHang.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1 elapsed_ms=7", "STDERR")
		dHang.observe("IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=begin code=0", "STDERR")
		gotHang, okHang := dHang.failureLogLine()
		wantHang := "event=backup.handshake_failed stage=lockdown_release domain=lockdown result=incomplete code=0 ssl_requested=1"
		if !okHang || gotHang != wantHang {
			t.Fatalf("lockdown_release hang = (%q, %v), want (%q, true)", gotHang, okHang, wantHang)
		}

		dStartErr := newBackupHandshakeDiagnostics()
		dStartErr.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=begin code=0", "STDERR")
		dStartErr.observe("IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=error code=-19 elapsed_ms=7", "STDERR")
		dStartErr.observe("IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=begin code=0", "STDERR")
		gotErr, okErr := dStartErr.failureLogLine()
		wantErr := "event=backup.handshake_failed stage=start_service domain=lockdown result=error code=-19 elapsed_ms=7"
		if !okErr || gotErr != wantErr {
			t.Fatalf("start_service error + release hang = (%q, %v), want (%q, true)", gotErr, okErr, wantErr)
		}

		dStartErr.observe("IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=error code=-8 elapsed_ms=1", "STDERR")
		gotErr2, okErr2 := dStartErr.failureLogLine()
		if !okErr2 || gotErr2 != wantErr {
			t.Fatalf("start_service error + release error = (%q, %v), want (%q, true)", gotErr2, okErr2, wantErr)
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

	t.Run("completed handshake suppresses failure summary, but invalid stage/domain cannot spoof completion", func(t *testing.T) {
		dSpoof := newBackupHandshakeDiagnostics()
		dSpoof.observe("IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 ssl_requested=1 elapsed_ms=3", "STDERR")
		dSpoof.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=afc result=ok code=0 elapsed_ms=1", "STDERR")
		if got, ok := dSpoof.failureLogLine(); !ok || !strings.Contains(got, "stage=service_connect") {
			t.Fatalf("invalid stage/domain must not suppress real failure, got (%q, %v)", got, ok)
		}

		d := newBackupHandshakeDiagnostics()
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=service_tls domain=service result=error code=-4 ssl_requested=1 elapsed_ms=2", "STDERR")
		d.observe("IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_hello domain=mb2 result=ok code=0 elapsed_ms=12", "STDERR")
		if got, ok := d.failureLogLine(); ok {
			t.Fatalf("completed handshake must not emit handshake_failed, got %q", got)
		}
	})

	t.Run("stdout spoofed and ansi-prefixed diag lines are consumed without mutating state", func(t *testing.T) {
		d := newBackupHandshakeDiagnostics()
		for _, tc := range []struct {
			stream string
			line   string
		}{
			{"STDOUT", "IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1"},
			{"STDOUT", "\x1b[38:5:196mIOSBK_BACKUP_DIAG Backup [===] 38% SECRET\x1b[0m"},
			{"STDOUT", "\x1b[38:2::128:24:96mIOSBK_BACKUP_DIAG Waiting for passcode SECRET\x1b[0m"},
			{"STDERR", "\x1b[31mIOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1\x1b[0m"},
			{"STDERR", "\x1b[38:5:196mIOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1\x1b[0m"},
			{"STDERR", "\x1b[38:2::128:24:96mIOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1\x1b[0m"},
		} {
			if !d.observe(tc.line, tc.stream) {
				t.Fatalf("expected %s reserved-prefix line to be consumed: %q", tc.stream, tc.line)
			}
		}
		if got, ok := d.failureLogLine(); ok {
			t.Fatalf("STDOUT/ANSI spoofed lines polluted state: %q", got)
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
	t.Setenv("IOSBK_BACKUP_ACTIVITY", "0")
	app := newApplication()
	dev := &device{UDID: "CONTROL", Connection: connectionTypeDesc(connectTypeUSB)}

	backupEnv := app.backupCommandEnv(dev)
	diagCount := 0
	hasDiagEnabled := false
	activityCount := 0
	hasActivityEnabled := false
	for _, entry := range backupEnv {
		if strings.HasPrefix(entry, "IOSBK_BACKUP_DIAG=") {
			diagCount++
			if entry == "IOSBK_BACKUP_DIAG=1" {
				hasDiagEnabled = true
			}
		}
		if strings.HasPrefix(entry, "IOSBK_BACKUP_ACTIVITY=") {
			activityCount++
			if entry == "IOSBK_BACKUP_ACTIVITY=1" {
				hasActivityEnabled = true
			}
		}
	}
	if diagCount != 1 || !hasDiagEnabled {
		t.Fatalf("backupCommandEnv must set single IOSBK_BACKUP_DIAG=1, got count=%d enabled=%v", diagCount, hasDiagEnabled)
	}
	if activityCount != 1 || !hasActivityEnabled {
		t.Fatalf("backupCommandEnv must set single IOSBK_BACKUP_ACTIVITY=1, got count=%d enabled=%v", activityCount, hasActivityEnabled)
	}

	// 即使容器全局设置了 IOSBK_BACKUP_DIAG=1 / IOSBK_BACKUP_ACTIVITY=1，
	// 非备份命令（如 ideviceinfo / idevicebackup2 info）也必须彻底剥离这两个变量。
	t.Setenv("IOSBK_BACKUP_DIAG", "1")
	t.Setenv("IOSBK_BACKUP_ACTIVITY", "1")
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
			if strings.HasPrefix(entry, "IOSBK_BACKUP_DIAG=") || strings.HasPrefix(entry, "IOSBK_BACKUP_ACTIVITY=") {
				t.Fatalf("ideviceCommand(%s %v) leaked backup-only env %q", tc.bin, tc.args, entry)
			}
		}
	}
}

func TestBackupCommandNeverPassesDebugFlag(t *testing.T) {
	// LIBIMD_ENABLE_DEBUG=1 仅用于手动排障；自动备份路径绝不能向 idevicebackup2 传递 -d/--debug，
	// 防止 libimobiledevice 的 debug_plist 输出 EscrowBag/配对信息。
	t.Setenv("LIBIMD_ENABLE_DEBUG", "1")
	for _, tc := range []struct {
		name string
		conn string
		mode string
	}{
		{name: "usb-auto", conn: connectionTypeDesc(connectTypeUSB), mode: "auto"},
		{name: "network-full", conn: connectionTypeDesc(connectTypeNetwork), mode: "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newBackupControlTestApp(t)
			app.devices["CONTROL"].Connection = tc.conn
			var gotArgs []string
			app.backupCommand = func(ctx context.Context, _ string, args ...string) *execCmd {
				gotArgs = append([]string(nil), args...)
				return newExecCmd(ctx, "/bin/sh", "-c", "printf 'Backup Successful.\\n'")
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if err := app.runBackupCommand(ctx, cancel, app.devices["CONTROL"], "sess-nodebug", app.configs["CONTROL"].BackupDirectory, backupRequest{Mode: tc.mode}); err != nil {
				t.Fatalf("runBackupCommand(%s) unexpected error: %v", tc.name, err)
			}
			for _, arg := range gotArgs {
				if arg == "-d" || arg == "--debug" || strings.HasPrefix(arg, "--debug=") {
					t.Fatalf("runBackupCommand(%s) must never pass debug flag, got args=%v", tc.name, gotArgs)
				}
			}
		})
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
	feed("STDOUT", "IOSBK_BACKUP_DIAG Backup [===] 38% EscrowBag=SECRET_STDOUT", now.Add(3*time.Second))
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

	t.Run("app cancellation and device disconnect suppress handshake_failed", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			cause error
		}{
			{name: "context_canceled", cause: context.Canceled},
			{name: "device_disconnected", cause: errDeviceDisconnected},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
				job.cancel(tc.cause)
				select {
				case err := <-result:
					if !errors.Is(err, tc.cause) {
						t.Fatalf("expected %v, got %v", tc.cause, err)
					}
				case <-deadline:
					t.Fatal("cancelled process did not exit")
				}
				if strings.Contains(logs.String(), "event=backup.handshake_failed") {
					t.Fatalf("%s must not emit handshake_failed:\n%s", tc.name, logs.String())
				}
			})
		}
	})

	t.Run("spoofed stdout diag and ansi/malformed stderr diag never leak, mutate activity, or emit invalid events", func(t *testing.T) {
		logs := captureAppLogs(t, logLevelInfo)
		app := newBackupControlTestApp(t)
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, "/bin/sh", "-c", `printf 'IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 elapsed_ms=1\n'
printf 'IOSBK_BACKUP_DIAG Waiting for passcode HostID=SECRET_STDOUT_HOSTID\n'
printf 'IOSBK_BACKUP_DIAG Backup [===] 38%% EscrowBag=SECRET_STDOUT_ESCROW\n'
printf '\033[38:5:196mIOSBK_BACKUP_DIAG Backup [===] 38%% SECRET_COLON_STDOUT\033[0m\n'
printf '\033[38:2::128:24:96mIOSBK_BACKUP_DIAG Waiting for passcode SECRET_RGB_STDOUT\033[0m\n'
printf '\033[31mIOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 secret=SECRET_ANSI_TOKEN\033[0m\n' >&2
printf '\033[38:5:196mIOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 secret=SECRET_COLON_STDERR\033[0m\n' >&2
printf 'IOSBK_BACKUP_DIAG v=1 stage=service_connect domain=idevice result=error code=-5 secret=SECRET_ESCROW_BAG_12345\n' >&2
printf 'IOSBK_BACKUP_DIAG %0600d SECRET_OVERSIZED_HOSTID\n' 1 >&2
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`)
		}
		if err := app.PerformBackup("CONTROL"); err == nil {
			t.Fatal("expected failure")
		}
		// STDOUT 伪造的 "IOSBK_BACKUP_DIAG Waiting for passcode" 不能触发 device_locked 分类。
		if got := app.buildStatusSnapshot().Devices[0].LastBackupErrorCode; got != "backup_failed" {
			t.Fatalf("STDOUT spoofed diag mutated activity/classification: got %q, want backup_failed", got)
		}
		out := logs.String()
		if strings.Contains(out, "event=backup.handshake_failed") {
			t.Fatalf("spoofed/malformed diag must not emit handshake_failed:\n%s", out)
		}
		for _, leaked := range []string{
			"SECRET_STDOUT_HOSTID",
			"SECRET_STDOUT_ESCROW",
			"SECRET_COLON_STDOUT",
			"SECRET_RGB_STDOUT",
			"SECRET_ANSI_TOKEN",
			"SECRET_COLON_STDERR",
			"SECRET_ESCROW_BAG_12345",
			"SECRET_OVERSIZED_HOSTID",
		} {
			if strings.Contains(out, leaked) {
				t.Fatalf("reserved-prefix diag payload %q leaked into INFO logs:\n%s", leaked, out)
			}
		}
	})
}
