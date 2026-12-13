package app

import (
	"context"
	"fmt"
	"iosbackup/internal/backupstore"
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
