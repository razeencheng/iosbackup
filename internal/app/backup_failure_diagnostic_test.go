package app

import (
	"context"
	"fmt"
	"iosbackup/internal/backupstore"
	"strings"
	"testing"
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
		// libimobiledevice 的工具没有 ErrorCode 208：设备在授权请求后中止会话时只报
		// mobilebackup2 (-256)（MOBILEBACKUP2_E_UNKNOWN_ERROR）。同一会话先要授权、再以
		// -256 收场，才说明设备没完成授权，而不是通道或网络原因。
		{"authorization request aborted with unknown error", `printf '*** Waiting for passcode to be entered on the device ***\n'
printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
exit 255`, "device_locked"},
		{"unknown error without authorization request stays generic", `printf 'ERROR: Could not receive from mobilebackup2 (-256)\n'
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

func TestBackupCapacityFailureDiagnosis(t *testing.T) {
	state, code := backupFailureState(fmt.Errorf("prepare backup work: %w", backupstore.ErrCapacity))
	if state != backupStateFailed || code != "storage_unavailable" {
		t.Fatalf("capacity failure reported as %s/%s", state, code)
	}
}
