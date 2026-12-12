package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"iosbackup/internal/i18n"
)

// exitStatus 构造一个带指定退出码的 *exec.ExitError，模拟 idevicebackup2 的真实失败方式。
func exitStatus(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatalf("expected non-zero exit for %d", code)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("exit %d: got %v", code, err)
	}
	return err
}

// 设备的 ErrorCode 207（加密备份缺/错密码）经 main() 的 return -207 只剩低 8 位，即 49。
func TestMobilebackup2ErrorCode(t *testing.T) {
	for _, tc := range []struct {
		exit int
		want int
	}{{49, 207}, {1, 255}, {127, 129}, {128, 0}, {255, 0}} {
		if got := mobilebackup2ErrorCode(exitStatus(t, tc.exit)); got != tc.want {
			t.Errorf("exit %d → %d，want %d", tc.exit, got, tc.want)
		}
	}
	if got := mobilebackup2ErrorCode(errors.New("boom")); got != 0 {
		t.Errorf("非退出错误应返回 0，得 %d", got)
	}
}

// idevicebackup2 把 "ErrorCode 207: ..." 打到 stdout，stderr 常常是空的；
// 两条线索任一条成立都必须识别成加密备份。
func TestIsEncryptedBackupFailure(t *testing.T) {
	cases := []struct {
		name string
		out  string
		err  error
		want bool
	}{
		{"文本-Invalid password", "ErrorCode 207: Invalid password when restoring encrypted backup (MBErrorDomain/207)", nil, true},
		{"文本-ErrorCode 207", "ErrorCode 207: (Unknown)", nil, true},
		{"退出码 49", "", exitStatus(t, 49), true},
		{"退出码 49 + 空输出", "", exitStatus(t, 49), true},
		{"普通失败", "", exitStatus(t, 1), false},
		{"普通错误", "some other error", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEncryptedBackupFailure([]byte(tc.out), tc.err); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

// 加密备份且没有已保存密码时，不应发起一次注定失败的设备查询：
// 返回的必须是"需要保存备份密码"，而不是 "exit status 49"。
func TestBackupListReportsMissingPasswordForEncryptedBackup(t *testing.T) {
	app := newBackupControlTestApp(t)
	writeIndexFixture(t, app.paths.BackupsRoot, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	calls := 0
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
		calls++
		return exitStatus(t, 49)
	})

	_, err := app.BackupList(context.Background(), "CONTROL")
	assertI18nCode(t, err, i18n.BackupPasswordMissing)
	if calls != 0 {
		t.Fatalf("加密备份缺密码时不应再调用设备，实际调用 %d 次", calls)
	}
}

// 已保存密码但密码错误：工具以退出码 49 失败、stderr 为空，仍须上报"密码不正确"。
func TestBackupListReportsIncorrectPasswordFromExitCode(t *testing.T) {
	app := newBackupControlTestApp(t)
	writeIndexFixture(t, app.paths.BackupsRoot, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	store, err := newAESSecretStore(testKey32(), tempSecretsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = store
	if err := store.SetBackupPassword("CONTROL", "wrong"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
		calls++
		return exitStatus(t, 49)
	})

	_, err = app.BackupList(context.Background(), "CONTROL")
	assertI18nCode(t, err, i18n.BackupPasswordIncorrect)
	if calls == 0 {
		t.Fatal("保存了密码时应实际执行查询")
	}
}

// 本地清单缺失（无法预先判断是否加密）时，退出码仍要能还原成可执行的提示。
func TestBackupListFallsBackToExitCodeWithoutManifest(t *testing.T) {
	app := newBackupControlTestApp(t)
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
		return exitStatus(t, 49)
	})

	_, err := app.BackupList(context.Background(), "CONTROL")
	assertI18nCode(t, err, i18n.BackupPasswordMissing)
}

// 非加密错误不得被吞成密码问题，仍要保留原始失败信息。
func TestBackupListKeepsUnrelatedFailure(t *testing.T) {
	app := newBackupControlTestApp(t)
	writeIndexFixture(t, app.paths.BackupsRoot, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><false/></dict></plist>`)
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "ERROR: Could not connect to device\n")
		return exitStatus(t, 2)
	})

	_, err := app.BackupList(context.Background(), "CONTROL")
	assertI18nCode(t, err, i18n.BackupListFailed)
	if !strings.Contains(err.Error(), "Could not connect") && !strings.Contains(errDetail(err), "Could not connect") {
		t.Fatalf("原始诊断应保留，得 %v", err)
	}
}

// HTTP 层：加密备份缺密码时返回的是可执行文案，不再是裸退出码。
func TestBackupListHTTPShowsPasswordHint(t *testing.T) {
	app := newBackupControlTestApp(t)
	writeIndexFixture(t, app.paths.BackupsRoot, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
		return exitStatus(t, 49)
	})

	w := httptest.NewRecorder()
	app.handleBackupList(w, httptest.NewRequest(http.MethodGet, "/api/backup-list/CONTROL", nil))
	body := w.Body.String()
	if w.Code != http.StatusConflict || !strings.Contains(body, i18n.BackupPasswordMissing) {
		t.Fatalf("status=%d body=%q", w.Code, body)
	}
	if strings.Contains(body, "exit status 49") {
		t.Fatalf("不应再把裸退出码暴露给用户: %q", body)
	}
}

// 备份信息接口同样不能只回裸退出码：stdout 里的 ErrorCode 207 必须转成可执行提示。
func TestBackupInfoReportsMissingPassword(t *testing.T) {
	app := newApplication()
	runner := &mockRunner{}
	app.cmdRunner = runner.run
	runner.outputFn = func(string, []string, []string) ([]byte, error) {
		return []byte("ErrorCode 207: Invalid password when restoring encrypted backup\n"), exitStatus(t, 49)
	}
	addOnlineDevice(app, "INFO-207", connectionTypeDesc(connectTypeUSB))

	_, err := app.BackupInfo(context.Background(), "INFO-207")
	assertI18nCode(t, err, i18n.BackupPasswordMissing)
}

func assertI18nCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际成功", want)
	}
	var coded *i18n.Error
	if !errors.As(err, &coded) {
		t.Fatalf("期望 i18n.Error %s，得 %T %v", want, err, err)
	}
	if coded.Code != want {
		t.Fatalf("code=%s want %s (err=%v)", coded.Code, want, err)
	}
}

func errDetail(err error) string {
	var coded *i18n.Error
	if errors.As(err, &coded) {
		return coded.Detail
	}
	return ""
}
