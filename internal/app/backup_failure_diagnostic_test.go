package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iosbackup/internal/backupstore"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupNativeDeviceLockedDiagnosis(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"native stdout error", `printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\n'
exit 48`, "device_locked"},
		{"stderr error", `printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\n' >&2
exit 48`, "device_locked"},
		{"authorization wait is not failure", `printf '*** Waiting for passcode to be entered on the device ***\n'
exit 1`, "backup_failed"},
		// 设备在未发送 DLMessageProcessMessage 的情况下中止会话时，工具只报
		// mobilebackup2 (-256)（MOBILEBACKUP2_E_UNKNOWN_ERROR），这一行本身不含根因。
		// 只有会话仍停在授权等待时，它才说明设备没完成授权。
		{"authorization request aborted with unknown error", `printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "device_locked"},
		{"native authorization signal aborted with unknown error", `printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "device_locked"},
		{"unknown error without authorization request stays generic", `printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "backup_failed"},
		// 授权完成、传输已经开始之后掉线，(-256) 属于通道失败，不能再报「设备锁屏」，
		// 否则会误导用户重新输密码。终态诊断在双流全部收束后执行，混合 STDOUT/STDERR 也保持确定性。
		{"unknown error after native authorization stays generic", `printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf 'IOSBK_ACTIVITY 1 waiting_device\n' >&2
printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "backup_failed"},
		{"unknown error after transfer progress stays generic", `printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'Receiving file /private/var/mobile/Media/DCIM/IMG_0001.HEIC\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "backup_failed"},
		// 备份内容里出现的同样文字不是诊断，不能触发锁屏判定。
		{"file text is not an unknown error", `printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'Receiving file ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "backup_failed"},
		{"file text with authorization prompt is not a diagnostic", `printf 'Receiving file Waiting for passcode\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "backup_failed"},
		// (-4) 是 MOBILEBACKUP2_E_SSL_ERROR，文档明确它不能唯一定位原因，不能当作锁屏。
		{"link error after authorization request stays generic", `printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'ERROR: Could not receive from mobilebackup2 (-4)\n'
exit 255`, "backup_failed"},
		{"file text is not a diagnostic", `printf 'Receiving file ErrorCode 208: Device locked (MBErrorDomain/208)\n'
exit 1`, "backup_failed"},
		{"successful completion wins", `printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\nBackup Successful.\n'`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newBackupControlTestApp(t)
			a.backupJobRecords = openJobTestStore(t, t.TempDir(), defaultBackupJobLimits())
			a.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
				return newExecCmd(ctx, "/bin/sh", "-c", tc.script)
			}
			err := a.PerformBackup("CONTROL")
			d := a.buildStatusSnapshot().Devices[0]
			if d.LastBackupErrorCode != tc.want {
				t.Fatalf("got %q, want %q (err=%v)", d.LastBackupErrorCode, tc.want, err)
			}
			if (err == nil) != (tc.want == "") {
				t.Fatalf("unexpected result: %v", err)
			}
			records := a.backupJobRecords.list("CONTROL")
			if len(records) != 1 || records[0].ErrorCode != tc.want {
				t.Fatalf("task did not retain diagnostic: %+v", records)
			}
			if tc.want == "device_locked" && strings.Contains(err.Error(), "MBErrorDomain") {
				t.Fatal("raw tool diagnostic escaped into public error")
			}
		})
	}
}

func TestBackupActivityCrossStreamDeviceLockedDiagnosis(t *testing.T) {
	type observedLine struct {
		stream string
		line   string
	}
	now := time.Now()
	for _, tc := range []struct {
		name  string
		lines []observedLine
		want  bool
	}{
		{
			name: "delayed stdout prompt after native transfer stays false",
			lines: []observedLine{
				{"STDERR", "IOSBK_ACTIVITY 0 waiting_authorization"},
				{"STDERR", "IOSBK_ACTIVITY 1 waiting_device"},
				{"STDERR", "IOSBK_ACTIVITY 2 receiving"},
				{"STDOUT", "*** Waiting for passcode to be entered on the device ***"},
				{"STDOUT", "Receiving file /private/var/mobile/Media/DCIM/IMG_0001.HEIC"},
				{"STDOUT", "ERROR: Could not receive from mobilebackup2 (-256)"},
			},
			want: false,
		},
		{
			name: "unknown error read before native post-auth activity stays false",
			lines: []observedLine{
				{"STDERR", "IOSBK_ACTIVITY 0 waiting_authorization"},
				{"STDOUT", "*** Waiting for passcode to be entered on the device ***"},
				{"STDOUT", "ERROR: Could not receive from mobilebackup2 (-256)"},
				{"STDERR", "IOSBK_ACTIVITY 1 waiting_device"},
			},
			want: false,
		},
		{
			name: "stdout read before stderr authorization abort is true",
			lines: []observedLine{
				{"STDOUT", "*** Waiting for passcode to be entered on the device ***"},
				{"STDERR", "IOSBK_ACTIVITY 0 preparing"},
				{"STDOUT", "ERROR: Could not receive from mobilebackup2 (-256)"},
				{"STDERR", "IOSBK_ACTIVITY 0 waiting_authorization"},
			},
			want: true,
		},
		{
			name: "native preparing abort with unknown error without auth stays false",
			lines: []observedLine{
				{"STDERR", "IOSBK_ACTIVITY 0 preparing"},
				{"STDOUT", "ERROR: Could not receive from mobilebackup2 (-256)"},
			},
			want: false,
		},
		{
			name: "explicit error code 208 after receiving stays true",
			lines: []observedLine{
				{"STDERR", "IOSBK_ACTIVITY 0 waiting_authorization"},
				{"STDERR", "IOSBK_ACTIVITY 1 waiting_device"},
				{"STDERR", "IOSBK_ACTIVITY 2 receiving"},
				{"STDOUT", "ErrorCode 208: Device locked (MBErrorDomain/208)"},
			},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activity := &backupActivity{last: now, phase: "preparing"}
			for i, event := range tc.lines {
				activity.observe(event.line, event.stream, now.Add(time.Duration(i)*time.Millisecond))
			}
			if got := activity.diagnosedDeviceLocked(); got != tc.want {
				t.Fatalf("diagnosedDeviceLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBackupCapacityFailureDiagnosis(t *testing.T) {
	state, code := backupFailureState(fmt.Errorf("prepare backup work: %w", backupstore.ErrCapacity))
	if state != backupStateFailed || code != "storage_unavailable" {
		t.Fatalf("capacity failure reported as %s/%s", state, code)
	}
}

func TestBackupFailureWarnSummaryUnderWarnLogLevel(t *testing.T) {
	previousLevel, previousWriter := currentLogLevel, log.Writer()
	t.Cleanup(func() {
		currentLogLevel = previousLevel
		log.SetOutput(previousWriter)
	})
	currentLogLevel = logLevelWarn

	cases := []struct {
		name           string
		script         string
		wantSubstrings []string
		forbidStrings  []string
	}{
		{
			name: "device error code logged at WARN without leaking file paths or device description",
			script: `printf 'IOSBK_ACTIVITY 1 receiving\n' >&2
printf 'Receiving file /private/var/mobile/Media/DCIM/IMG_0001.HEIC\n'
printf 'ErrorCode 205: Failed to move Documents/Private Tax 2026.pdf (MBErrorDomain/205)\n'
printf 'Backup Failed (Error Code 205).\n'
exit 205`,
			wantSubstrings: []string{
				"WARN CONTROL:",
				"event=backup.failed",
				"code=backup_failed",
				"transport=usb",
				"mode=auto",
				"phase=receiving",
				"exit_code=205",
				"ErrorCode 205 (MBErrorDomain/205)",
				"Backup Failed (Error Code 205).",
			},
			forbidStrings: []string{
				"IMG_0001.HEIC",
				"/private/var/mobile",
				"Documents/Private Tax 2026.pdf",
				"Private Tax",
			},
		},
		{
			name: "local write error redacts quoted backup path",
			script: `printf 'IOSBK_ACTIVITY 1 receiving\n' >&2
printf "Error opening '/backups/CONTROL/ab/secret_photo.jpg' for writing: No space left on device\n"
printf 'Backup Failed (Error Code 1).\n'
exit 1`,
			wantSubstrings: []string{
				"WARN CONTROL:",
				"event=backup.failed",
				"exit_code=1",
				"Error opening '<path>' for writing: No space left on device",
			},
			forbidStrings: []string{
				"secret_photo.jpg",
				"/backups/CONTROL",
			},
		},
		{
			name: "post-auth mobilebackup2 (-256) surfaces channel diagnostic at WARN",
			script: `printf 'IOSBK_ACTIVITY 0 waiting_authorization\n' >&2
printf 'IOSBK_ACTIVITY 1 waiting_device\n' >&2
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`,
			wantSubstrings: []string{
				"WARN CONTROL:",
				"event=backup.failed",
				"code=backup_failed",
				"phase=waiting_device",
				"exit_code=255",
				"ERROR: Could not receive from mobilebackup2 (-256)",
			},
		},
		{
			name: "exit zero without confirmation logs exit_code=0 and tool diagnostic",
			script: `printf 'No device found with udid CONTROL.\n'
exit 0`,
			wantSubstrings: []string{
				"WARN CONTROL:",
				"event=backup.failed",
				"phase=preparing",
				"exit_code=0",
				"No device found with udid CONTROL.",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log.SetOutput(&logs)

			jobsDir := t.TempDir()
			a := newBackupControlTestApp(t)
			a.backupJobRecords = openJobTestStore(t, jobsDir, defaultBackupJobLimits())
			a.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
				return newExecCmd(ctx, "/bin/sh", "-c", tc.script)
			}

			if err := a.PerformBackup("CONTROL"); err == nil {
				t.Fatal("expected backup failure")
			}
			got := logs.String()
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(got, want) {
					t.Fatalf("WARN failure log missing %q:\n%s", want, got)
				}
			}
			for _, forbidden := range tc.forbidStrings {
				if strings.Contains(got, forbidden) {
					t.Fatalf("WARN failure log leaked %q:\n%s", forbidden, got)
				}
			}

			// 先等待异步任务记录落盘，再断言 *.events.jsonl 存在、含终态事件且维持封闭 schema。
			syncJobs(t, a.backupJobRecords)
			entries, err := os.ReadDir(jobsDir)
			if err != nil {
				t.Fatal(err)
			}
			eventFiles := 0
			sawFailedEvent := false
			allowedKeys := map[string]bool{
				"cursor": true, "at": true, "code": true, "mode": true,
				"phase": true, "percent": true, "bytes": true, "error_code": true,
			}
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".events.jsonl") {
					continue
				}
				eventFiles++
				raw, readErr := os.ReadFile(filepath.Join(jobsDir, entry.Name()))
				if readErr != nil {
					t.Fatal(readErr)
				}
				content := string(raw)
				for _, forbidden := range append([]string{"ErrorCode 205", "No space left", "mobilebackup2"}, tc.forbidStrings...) {
					if strings.Contains(content, forbidden) {
						t.Fatalf("events.jsonl must not contain raw diagnostic %q:\n%s", forbidden, content)
					}
				}
				for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
					if strings.TrimSpace(line) == "" {
						continue
					}
					var obj map[string]any
					if err := json.Unmarshal([]byte(line), &obj); err != nil {
						t.Fatalf("invalid jsonl event line %q: %v", line, err)
					}
					for key := range obj {
						if !allowedKeys[key] {
							t.Fatalf("events.jsonl leaked unexpected schema field %q in %q", key, line)
						}
					}
					var ev backupJobEvent
					if err := json.Unmarshal([]byte(line), &ev); err != nil || !validJobEvent(ev) {
						t.Fatalf("events.jsonl failed closed schema validation: err=%v ev=%+v line=%q", err, ev, line)
					}
					if ev.Code == backupStateFailed && ev.ErrorCode == "backup_failed" {
						sawFailedEvent = true
					}
				}
			}
			if eventFiles != 1 || !sawFailedEvent {
				t.Fatalf("expected 1 flushed events.jsonl with terminal failed event, got files=%d sawFailed=%v", eventFiles, sawFailedEvent)
			}
		})
	}
}

func TestBackupFailureDiagnosticLineRedactionAndBounds(t *testing.T) {
	// 忽略备份文件传输行，即使文件名里包含 ErrorCode 或 ERROR:。
	for _, ignored := range []string{
		"Receiving file /private/var/mobile/Media/DCIM/IMG_0001.HEIC",
		"Sending file ErrorCode 208: Device locked (MBErrorDomain/208)",
		"Receiving file ERROR: Could not receive from mobilebackup2 (-256)",
		"IOSBK_ACTIVITY 12 receiving",
		"Backup [====] 50.0%",
	} {
		if got, ok := matchBackupDiagnosticLine(ignored); ok {
			t.Fatalf("line %q must be ignored, got %q", ignored, got)
		}
	}

	got, ok := matchBackupDiagnosticLine("ERROR: Could not access /private/var/mobile/Library/SMS/sms.db (MBErrorDomain/100)")
	if !ok {
		t.Fatal("expected ERROR line to match")
	}
	if got != "ERROR: Could not access <path> (MBErrorDomain/100)" {
		t.Fatalf("unexpected redacted diagnostic: %q", got)
	}

	// 设备 ErrorCode 行只保留错误码与 (Domain/Code) 标记，绝不透传相对路径等自由文本。
	if got, ok := matchBackupDiagnosticLine("ErrorCode 205: Failed to move Documents/secret.jpg (MBErrorDomain/205)"); !ok || got != "ErrorCode 205 (MBErrorDomain/205)" {
		t.Fatalf("ErrorCode line leaked description: ok=%v got=%q", ok, got)
	}
	if got, ok := matchBackupDiagnosticLine("ErrorCode 208: Device locked (MBErrorDomain/208)"); !ok || got != "ErrorCode 208 (MBErrorDomain/208): Device locked" {
		t.Fatalf("ErrorCode 208 unexpected format: ok=%v got=%q", ok, got)
	}
	// 文件操作错误即使不含斜杠的相对文件名也应脱敏。
	if got, ok := matchBackupDiagnosticLine("Error opening 'secret.jpg' for writing: Permission denied"); !ok || got != "Error opening '<path>' for writing: Permission denied" {
		t.Fatalf("bare relative filename was not redacted: ok=%v got=%q", ok, got)
	}
	// Go 原始 PathError 在 formatBackupFailureLog 中同样脱敏且移除换行。
	app := newApplication()
	job := &backupJob{device: &device{UDID: "CONTROL", Connection: connectTypeUSB}, request: backupRequest{Mode: "auto"}}
	pathErr := &os.PathError{Op: "mkdir", Path: "/backups/private-dir\nforged=1", Err: os.ErrPermission}
	summary := app.formatBackupFailureLog(job, pathErr)
	if strings.Contains(summary, "\n") || strings.Contains(summary, "/backups/private-dir") || !strings.Contains(summary, "<path>") {
		t.Fatalf("formatBackupFailureLog did not sanitize PathError: %q", summary)
	}

	// 超过 4 条时保留前两条与后两条，既留首个根因也留终态结论。
	a := &backupActivity{}
	for _, line := range []string{
		"ERROR: Could not connect to lockdownd, error code -5",
		"ERROR: Could not start service com.apple.mobilebackup2: Invalid HostID",
		"ERROR: Could not read file 1",
		"ERROR: Could not read file 2",
		"ErrorCode 205: Not enough disk space (MBErrorDomain/205)",
		"Backup Failed (Error Code 205).",
	} {
		if sanitized, ok := matchBackupDiagnosticLine(line); ok {
			a.appendDiagnosticUnsafe(sanitized)
		}
	}
	want := []string{
		"ERROR: Could not connect to lockdownd, error code -5",
		"ERROR: Could not start service com.apple.mobilebackup2: Invalid HostID",
		"ErrorCode 205 (MBErrorDomain/205)",
		"Backup Failed (Error Code 205).",
	}
	if len(a.diagnostics) != len(want) {
		t.Fatalf("diagnostics len = %d, want %d: %#v", len(a.diagnostics), len(want), a.diagnostics)
	}
	for i := range want {
		if a.diagnostics[i] != want[i] {
			t.Fatalf("diagnostics[%d] = %q, want %q", i, a.diagnostics[i], want[i])
		}
	}
}
