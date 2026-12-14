package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/i18n"
)

func exitStatus(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("exit %d: got %v", code, err)
	}
	return err
}

func writeDeviceManifestFixture(t *testing.T, root, udid, data string) string {
	t.Helper()
	dir := filepath.Join(root, udid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIndexFixture(t, dir, "Manifest.plist", data)
	return dir
}

func saveTestBackupPassword(t *testing.T, app *application, udid, pw string) {
	t.Helper()
	store, err := newAESSecretStore(testKey32(), tempSecretsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = store
	if err := store.SetBackupPassword(udid, pw); err != nil {
		t.Fatal(err)
	}
}

func assertI18nCode(t *testing.T, err error, want string) {
	t.Helper()
	var coded *i18n.Error
	if !errors.As(err, &coded) || coded.Code != want {
		t.Fatalf("err=%v want code=%s", err, want)
	}
}

func errDetail(err error) string {
	var coded *i18n.Error
	if errors.As(err, &coded) {
		return coded.Detail
	}
	return ""
}

// 设备的 ErrorCode 207 经 main() 的 return -207 只剩低 8 位（49）；≥128 与信号退出混杂不解码。
func TestMobilebackup2ErrorCode(t *testing.T) {
	for _, tc := range []struct{ exit, want int }{{49, 207}, {1, 255}, {127, 129}, {128, 0}, {255, 0}} {
		if got := mobilebackup2ErrorCode(exitStatus(t, tc.exit)); got != tc.want {
			t.Errorf("exit %d → %d，want %d", tc.exit, got, tc.want)
		}
	}
	if got := mobilebackup2ErrorCode(errors.New("boom")); got != 0 {
		t.Errorf("非退出错误应返回 0，得 %d", got)
	}
}

// 统一校验文本与退出码分类、显式非 207 优先级、文件名/路径防误判以及取消超时保护。
func TestEncryptedBackupDiagnostics(t *testing.T) {
	cases := []struct {
		name string
		out  string
		err  error
		want bool
	}{
		{"真机Status+ErrorCode 207", "Backup [....] 0%\rStatus     ErrorCode 207: Invalid password when restoring encrypted backup (MBErrorDomain/207).\r\n", nil, true},
		{"含逗号ErrorCode 207", "Status     ErrorCode 207: Invalid password, please try again (MBErrorDomain/207)\n", nil, true},
		{"ErrorCode 207冒号", "ErrorCode 207: (Unknown)", nil, true},
		{"MBErrorDomain/207", "failure (MBErrorDomain/207)", nil, true},
		{"纯Invalid password", "Invalid password, please try again\n", nil, true},
		{"空格后含逗号Invalid password", "Invalid password when restoring encrypted backup, please try again\n", nil, true},
		{"退出码49回退", "Sending CONTROL/Manifest.plist\n", exitStatus(t, 49), true},
		{"防误判-ErrorCode 463覆盖49与续行", "ErrorCode 463: quota exceeded\nInvalid password was not checked\n", exitStatus(t, 49), false},
		{"防误判-ErrorCode 463多行含207标记", "ErrorCode 463: disk full\nErrorCode 207: nested\nfailure (MBErrorDomain/207)\n", exitStatus(t, 49), false},
		{"防误判-负ErrorCode -1覆盖续行", "ErrorCode -1: quota exceeded\nInvalid password was not checked\n", exitStatus(t, 1), false},
		{"防误判-ErrorCode 2070与2070标记", "ErrorCode 2070: failure (MBErrorDomain/2070)", exitStatus(t, 2), false},
		{"防误判-CSV文件名", "ErrorCode 207: notes,HomeDomain,64\nInvalid password,HomeDomain,64\nInvalid password.txt,HomeDomain,64\n", exitStatus(t, 2), false},
		{"防误判-目录路径含敏感词", "ERROR: Backup directory \"/backups/Invalid password archive\" does not exist!\nERROR: Backup directory \"/backups/MBErrorDomain/207\" does not exist!\n", exitStatus(t, 255), false},
		{"防误判-命令取消", "Invalid password\n", context.Canceled, false},
		{"防误判-命令超时", "Invalid password\n", context.DeadlineExceeded, false},
		{"普通失败", "some other error", exitStatus(t, 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEncryptedBackupFailure([]byte(tc.out), tc.err); got != tc.want {
				t.Fatalf("isEncryptedBackupFailure=%v want %v", got, tc.want)
			}
			noPw := encryptedBackupPasswordError(tc.err, false, []byte(tc.out), nil)
			withPw := encryptedBackupPasswordError(tc.err, true, []byte(tc.out), nil)
			if !tc.want {
				if noPw != nil || withPw != nil {
					t.Fatalf("不应命中密码错误: noPw=%v withPw=%v", noPw, withPw)
				}
				return
			}
			assertI18nCode(t, noPw, i18n.BackupPasswordMissing)
			assertI18nCode(t, withPw, i18n.BackupEncryptedQueryUnsupported)
		})
	}
}

// 校验本地加密清单预检严格按 <root>/<udid>/Manifest.plist 读取，拒绝根目录残留与符号链接。
func TestBackupManifestEncrypted(t *testing.T) {
	app := newBackupControlTestApp(t)
	writeIndexFixture(t, app.paths.BackupsRoot, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	if app.backupManifestEncrypted(context.Background(), "CONTROL", app.paths.BackupsRoot) {
		t.Fatal("不应读取备份根目录的 Manifest.plist")
	}

	outside := t.TempDir()
	writeIndexFixture(t, outside, "Manifest.plist", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	if err := os.Symlink(outside, filepath.Join(app.paths.BackupsRoot, "CONTROL")); err != nil {
		t.Fatal(err)
	}
	if app.backupManifestEncrypted(context.Background(), "CONTROL", app.paths.BackupsRoot) {
		t.Fatal("不应跟随符号链接读取 Manifest.plist")
	}

	historyRoot := filepath.Join(t.TempDir(), "objects", "pt-001")
	writeDeviceManifestFixture(t, historyRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
	if !app.backupManifestEncrypted(context.Background(), "CONTROL", historyRoot) {
		t.Fatal("历史快照目录下的 <root>/<udid>/Manifest.plist 应识别为加密")
	}
}

func TestBackupListEncryptedDiagnostics(t *testing.T) {
	t.Run("缺密码预检在在线捕获前短路", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
		calls := 0
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
			calls++
			return exitStatus(t, 49)
		})
		_, err := app.BackupList(context.Background(), "CONTROL")
		assertI18nCode(t, err, i18n.BackupPasswordMissing)
		if calls != 0 || app.backupIndex != nil {
			t.Fatalf("应短路且不触发在线捕获: calls=%d index=%v", calls, app.backupIndex)
		}
	})

	t.Run("已保存密码仍遇49诚实报unsupported", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
		saveTestBackupPassword(t, app, "CONTROL", "saved-password")
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
			return exitStatus(t, 49)
		})
		_, err := app.BackupList(context.Background(), "CONTROL")
		assertI18nCode(t, err, i18n.BackupEncryptedQueryUnsupported)
	})

	t.Run("无清单时走stdout诊断与退出码49回退", func(t *testing.T) {
		for _, tc := range []struct {
			out  string
			exit int
		}{
			{"ErrorCode 207: Invalid password when restoring encrypted backup (MBErrorDomain/207)\n", 1},
			{"", 49},
		} {
			app := newBackupControlTestApp(t)
			app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
				_, _ = io.WriteString(stdout, tc.out)
				return exitStatus(t, tc.exit)
			})
			_, err := app.BackupList(context.Background(), "CONTROL")
			assertI18nCode(t, err, i18n.BackupPasswordMissing)
		}
	})

	t.Run("合法文件行成功时不丢行、普通失败时不误判", func(t *testing.T) {
		rows := "ErrorCode 207: notes,HomeDomain,64\nInvalid password,HomeDomain,64\n\"a\nInvalid password\n\",HomeDomain,128\n"
		app := newBackupControlTestApp(t)
		writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><false/></dict></plist>`)
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, rows)
			return nil
		})
		entries, err := app.BackupList(context.Background(), "CONTROL")
		if err != nil || len(entries) != 3 || entries[0].Fields[0] != "ErrorCode 207: notes" || entries[1].Fields[0] != "Invalid password" {
			t.Fatalf("成功清单应无损保留 3 行: err=%v entries=%+v", err, entries)
		}

		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, stderr io.Writer) error {
			_, _ = io.WriteString(stdout, rows)
			_, _ = io.WriteString(stderr, "ERROR: connection lost\n")
			return exitStatus(t, 2)
		})
		_, err = app.BackupList(context.Background(), "CONTROL")
		assertI18nCode(t, err, i18n.BackupListFailed)
		if !strings.Contains(errDetail(err), "connection lost") {
			t.Fatalf("应保留 stderr 连接错误，得 %q", errDetail(err))
		}
	})

	t.Run("非207 stdout错误与双流detail保留", func(t *testing.T) {
		for _, tc := range []struct {
			stdout, stderr string
			exit           int
			wants          []string
		}{
			{"ErrorCode 463: 12 MB / 32 MB quota error\n", "", 49, []string{"ErrorCode 463: 12 MB / 32 MB quota error"}},
			{"ErrorCode -1: quota exceeded\nInvalid password was not checked\n", "", 49, []string{"ErrorCode -1: quota exceeded"}},
			{"Error requesting backup list from device, error code -5\n", "", 255, []string{"Error requesting backup list from device, error code -5"}},
			{"ERROR: failed after 12 MB / 32 MB\n", "", 1, []string{"ERROR: failed after 12 MB / 32 MB"}},
			{"ErrorCode 463: quota exceeded\n", "warning: stream interrupted\n", 49, []string{"ErrorCode 463: quota exceeded", "warning: stream interrupted"}},
		} {
			app := newBackupControlTestApp(t)
			app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, stderr io.Writer) error {
				_, _ = io.WriteString(stdout, tc.stdout)
				_, _ = io.WriteString(stderr, tc.stderr)
				return exitStatus(t, tc.exit)
			})
			for _, path := range []string{"/api/backup-list/CONTROL", "/api/backup-list/CONTROL?format=csv"} {
				w := httptest.NewRecorder()
				app.handleBackupList(w, httptest.NewRequest(http.MethodGet, path, nil))
				var resp struct {
					Code   string `json:"code"`
					Detail string `json:"detail"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusConflict || resp.Code != i18n.BackupListFailed {
					t.Fatalf("path=%s 应返 409 BackupListFailed: status=%d body=%q", path, w.Code, w.Body.String())
				}
				for _, want := range tc.wants {
					if !strings.Contains(resp.Detail, want) {
						t.Fatalf("path=%s detail 缺少 %q: %q", path, want, resp.Detail)
					}
				}
			}
		}
	})

	t.Run("64KiB暂存阈值-成功无损补发与失败保留463", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		const extraRows = (maxCommandErrorBytes / 24) + 50
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "ErrorCode 207: notes\n")
			for i := 0; i < extraRows; i++ {
				_, _ = io.WriteString(stdout, "file.db,HomeDomain,1024\n")
			}
			return nil
		})
		entries, total, truncated, err := app.BackupListLimited(context.Background(), "CONTROL", extraRows+10)
		if err != nil || truncated || total != extraRows+1 || len(entries) != extraRows+1 {
			t.Fatalf("超阈值成功清单应无损返回: err=%v total=%d len=%d", err, total, len(entries))
		}

		longCont := strings.Repeat("verbose diagnostic continuation line for quota failure\n", (maxCommandErrorBytes/55)+10)
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "ErrorCode 463: quota exceeded\n"+longCont)
			return exitStatus(t, 49)
		})
		_, err = app.BackupList(context.Background(), "CONTROL")
		assertI18nCode(t, err, i18n.BackupListFailed)
		if !strings.Contains(errDetail(err), "ErrorCode 463: quota exceeded") {
			t.Fatalf("超阈值失败应保留 463 原文，得 %q", errDetail(err))
		}
	})

	t.Run("真机15列CSV立即流式输出与onRow写错隔离", func(t *testing.T) {
		const realRow = "deadbeef, cafebabe, 100644, 19665, 25, 25, 2026-05-24 01:27:14, 2026-05-24 01:27:14, 2026-02-07 09:21:06, 45056, 4, WirelessDomain, Library/Databases/CellularUsage.db, , {}\n"
		if !isCSVDataRecord(strings.TrimSuffix(realRow, "\n")) {
			t.Fatal("真机 15 列格式应直接识别为 CSV")
		}
		app := newBackupControlTestApp(t)
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, realRow)
			return exitStatus(t, 2)
		})
		wCSV := httptest.NewRecorder()
		aborted := false
		func() {
			defer func() { aborted = recover() == http.ErrAbortHandler }()
			app.handleBackupList(wCSV, httptest.NewRequest(http.MethodGet, "/api/backup-list/CONTROL?format=csv", nil))
		}()
		if !aborted || !strings.Contains(wCSV.Body.String(), "CellularUsage.db") {
			t.Fatalf("真机首行应即时流式写出并在失败时中止: aborted=%v body=%q", aborted, wCSV.Body.String())
		}

		sentinel := errors.New("client write failed")
		app.streamCmdRunner = streamRunnerFunc(func(cmdCtx context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "ErrorCode 463: quota exceeded\n"+strings.Repeat("file.db,HomeDomain,64\n", (maxCommandErrorBytes/22)+10))
			<-cmdCtx.Done()
			return exitStatus(t, 49)
		})
		if _, err := app.streamBackupList(context.Background(), "CONTROL", func([]string) error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("onRow 写错不得被子进程错误覆盖，得 %v", err)
		}
	})

	t.Run("超限记录、在线索引审计一致与真实子进程超时", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "\""+strings.Repeat("a", backupIndexMaxRecordBytes+16)+"\nInvalid password\n\",HomeDomain,64\n")
			return exitStatus(t, 1)
		})
		_, err := app.BackupList(context.Background(), "CONTROL")
		assertI18nCode(t, err, i18n.BackupListRecordLimit)

		audit := &backupListCacheAudit{safe: true}
		_, _ = io.WriteString(audit, "ERROR: failed after 12 MB / 32 MB\nfile.db,HomeDomain,64\n")
		if audit.complete() {
			t.Fatal("含单列 ERROR 诊断行时在线索引审计不得标记为安全")
		}

		app.streamCmdRunner = streamRunnerFunc(func(cmdCtx context.Context, _ string, _, _ []string, stdout, stderr io.Writer) error {
			return (defaultStreamCmdRunner{}).Run(cmdCtx, "/bin/sh", []string{"-c", `printf "Invalid password\n"; trap "exit 130" INT; sleep 30 & wait $!`}, nil, stdout, stderr)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		_, err = app.BackupList(ctx, "CONTROL")
		assertI18nCode(t, err, i18n.BackupListFailed)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("真实子进程超时应保留 DeadlineExceeded，得 %v", err)
		}
	})
}

func TestBackupListHTTPEncryptedErrors(t *testing.T) {
	cases := []struct {
		name    string
		savedPw bool
		stdout  string
		want    string
	}{
		{"已保存密码+含逗号207", true, "Sending CONTROL/Manifest.plist\nStatus     ErrorCode 207: Invalid password, please try again (MBErrorDomain/207)\n", i18n.BackupEncryptedQueryUnsupported},
		{"无ErrorCode前缀多行Invalid password", false, "Invalid password when restoring encrypted backup, please try again\nretry later\n", i18n.BackupPasswordMissing},
		{"前置警告Could not read Info.plist后遇207", false, "Could not read Info.plist\nStatus     ErrorCode 207: Invalid password when restoring encrypted backup (MBErrorDomain/207).\n", i18n.BackupPasswordMissing},
		{"207后接未闭合引号", false, "ErrorCode 207: Invalid password\n\"unclosed quote\n", i18n.BackupPasswordMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newBackupControlTestApp(t)
			if tc.savedPw {
				saveTestBackupPassword(t, app, "CONTROL", "saved-password")
			}
			app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
				_, _ = io.WriteString(stdout, tc.stdout)
				return exitStatus(t, 49)
			})
			for _, path := range []string{"/api/backup-list/CONTROL", "/api/backup-list/CONTROL?format=csv"} {
				w := httptest.NewRecorder()
				app.handleBackupList(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "exit status 49") {
					t.Fatalf("path=%s status=%d body=%q want %s", path, w.Code, w.Body.String(), tc.want)
				}
				if w.Header().Get("Content-Disposition") != "" {
					t.Fatalf("path=%s 409 不应保留 CSV 下载头", path)
				}
			}
		})
	}
}

// 方案 2A：/api/backup-info/{udid} 对加密查询明确错误返回 409，其余故障保持 200 + size_human 降级。
func TestBackupInfoEncryptedDiagnosticsAndHTTP(t *testing.T) {
	t.Run("缺密码预检短路返回409", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><true/></dict></plist>`)
		calls := 0
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
			calls++
			return exitStatus(t, 49)
		})
		w := httptest.NewRecorder()
		app.handleBackupInfo(w, httptest.NewRequest(http.MethodGet, "/api/backup-info/CONTROL", nil))
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), i18n.BackupPasswordMissing) || calls != 0 {
			t.Fatalf("status=%d calls=%d body=%q", w.Code, calls, w.Body.String())
		}
	})

	t.Run("已保存密码遇207返回409 unsupported与stderr密码诊断返回409", func(t *testing.T) {
		app := newBackupControlTestApp(t)
		saveTestBackupPassword(t, app, "CONTROL", "saved-password")
		app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "ErrorCode 207: Invalid password when restoring encrypted backup\n")
			return exitStatus(t, 49)
		})
		w := httptest.NewRecorder()
		app.handleBackupInfo(w, httptest.NewRequest(http.MethodGet, "/api/backup-info/CONTROL", nil))
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), i18n.BackupEncryptedQueryUnsupported) {
			t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
		}

		appNoPw := newBackupControlTestApp(t)
		appNoPw.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "Invalid password, please try again\n")
			return exitStatus(t, 1)
		})
		w2 := httptest.NewRecorder()
		appNoPw.handleBackupInfo(w2, httptest.NewRequest(http.MethodGet, "/api/backup-info/CONTROL", nil))
		if w2.Code != http.StatusConflict || !strings.Contains(w2.Body.String(), i18n.BackupPasswordMissing) {
			t.Fatalf("stderr 密码诊断应返 409: status=%d body=%q", w2.Code, w2.Body.String())
		}
	})

	t.Run("非密码错误（含463、超1MiB进度尾、目录路径与超时）保持200与size_human降级", func(t *testing.T) {
		for _, tc := range []struct {
			name, stdout, stderr string
			exit                 int
		}{
			{"普通连接失败", "", "ERROR: Could not connect to device\n", 2},
			{"ErrorCode 463覆盖49", "ErrorCode 463: quota exceeded\nInvalid password was not checked\n", "", 49},
			{"超1MiB进度后ErrorCode 463", strings.Repeat("Backup [....] 0%\n", (1<<20)/17+64) + "ErrorCode 463: quota exceeded\n", "", 49},
			{"目录路径含敏感词", "", "ERROR: Backup directory \"/backups/Invalid password archive\" does not exist!\n", 255},
		} {
			app := newBackupControlTestApp(t)
			dir := writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><false/></dict></plist>`)
			writeIndexFixture(t, dir, "payload.bin", strings.Repeat("x", 2048))
			app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, stderr io.Writer) error {
				_, _ = io.WriteString(stdout, tc.stdout)
				_, _ = io.WriteString(stderr, tc.stderr)
				return exitStatus(t, tc.exit)
			})
			w := httptest.NewRecorder()
			app.handleBackupInfo(w, httptest.NewRequest(http.MethodGet, "/api/backup-info/CONTROL", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("%s 应保持 200 降级，得 status=%d body=%q", tc.name, w.Code, w.Body.String())
			}
			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if info, ok := resp["info"].(string); !ok || info != "" {
				t.Fatalf("%s info 应为空串: %+v", tc.name, resp)
			}
			if sizeHuman, ok := resp["size_human"].(string); !ok || sizeHuman == "" || sizeHuman == "0 B" {
				t.Fatalf("%s 应保留磁盘大小: %+v", tc.name, resp)
			}
		}

		// 真实子进程超时同样应保持 200 降级而非 409。
		app := newBackupControlTestApp(t)
		dir := writeDeviceManifestFixture(t, app.paths.BackupsRoot, "CONTROL", `<plist><dict><key>IsEncrypted</key><false/></dict></plist>`)
		writeIndexFixture(t, dir, "payload.bin", strings.Repeat("x", 1024))
		app.streamCmdRunner = streamRunnerFunc(func(cmdCtx context.Context, _ string, _, _ []string, stdout, stderr io.Writer) error {
			return (defaultStreamCmdRunner{}).Run(cmdCtx, "/bin/sh", []string{"-c", `printf "Invalid password\n"; trap "exit 130" INT; sleep 30 & wait $!`}, nil, stdout, stderr)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		w := httptest.NewRecorder()
		app.handleBackupInfo(w, httptest.NewRequest(http.MethodGet, "/api/backup-info/CONTROL", nil).WithContext(ctx))
		if w.Code != http.StatusOK {
			t.Fatalf("真实子进程超时 /api/backup-info 应保持 200 降级，得 status=%d body=%q", w.Code, w.Body.String())
		}
	})
}

// 受管历史快照缺凭据或运行期密文无法解密时，不回退设备当前别名，统一走加密清单预检返 409 api.backup_password_missing。
func TestManagedHistoryEncryptedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mismatch bool
	}{
		{"缺失代际凭据条目", false},
		{"运行期凭据解密失败", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := historyTestApp(t)
			secretsPath := filepath.Join(app.paths.ConfigsRoot, "history-secrets.enc")
			secrets, err := newAESSecretStore(testKey32(), secretsPath)
			if err != nil {
				t.Fatal(err)
			}
			app.secretStore = secrets
			app.backupGenerations.secrets = secrets
			app.cmdRunner = (&mockRunner{}).run

			if err := app.SetBackupEncryption(context.Background(), "CONTROL", true, "saved-password"); err != nil {
				t.Fatal(err)
			}
			encryptedHistoryCommand(t, app, "keybag-1", nil)
			if err := app.PerformBackup("CONTROL"); err != nil {
				t.Fatal(err)
			}
			var ref string
			for _, p := range historyPoints(t, app) {
				ref = p.Generation.CredentialRef
			}
			if ref == "" {
				t.Fatal("受管加密快照应记录 CredentialRef")
			}
			if tc.mismatch {
				otherKey := testKey32()
				otherKey[0] ^= 0xff
				mismatched, err := newAESSecretStore(otherKey, secretsPath)
				if err != nil {
					t.Fatal(err)
				}
				app.secretStore = mismatched
				app.backupGenerations.secrets = mismatched
			} else {
				// 刻意保留设备别名，验证来源隔离。
				if err := secrets.DeleteSecret(credentialKey("CONTROL", ref)); err != nil {
					t.Fatal(err)
				}
			}

			calls := 0
			app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, _, _ io.Writer) error {
				calls++
				return exitStatus(t, 49)
			})
			for _, path := range []string{"/api/backup-list/CONTROL", "/api/backup-info/CONTROL"} {
				w := httptest.NewRecorder()
				if strings.Contains(path, "list") {
					app.handleBackupList(w, httptest.NewRequest(http.MethodGet, path, nil))
				} else {
					app.handleBackupInfo(w, httptest.NewRequest(http.MethodGet, path, nil))
				}
				if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), i18n.BackupPasswordMissing) {
					t.Fatalf("path=%s status=%d body=%q", path, w.Code, w.Body.String())
				}
			}
			if calls != 0 {
				t.Fatalf("应走本地加密清单预检短路，实际调用 %d 次", calls)
			}
		})
	}
}

func TestBackupListFailureDoesNotLeakCSVRowsIntoDiagDetail(t *testing.T) {
	app := newBackupControlTestApp(t)
	app.streamCmdRunner = streamRunnerFunc(func(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
		// 首行诊断后紧跟正常 CSV 行和文件名含 ErrorCode 208 的 CSV 行，最后异常退出。
		_, _ = io.WriteString(stdout, "ErrorCode 205: transient notice\n")
		_, _ = io.WriteString(stdout, "HomeDomain,private/secret-tax-return.pdf,1024\n")
		_, _ = io.WriteString(stdout, "ErrorCode 208: notes,HomeDomain,64\n")
		return exitStatus(t, 1)
	})
	_, err := app.streamBackupList(context.Background(), "CONTROL", func([]string) error { return nil })
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "secret-tax-return.pdf") || strings.Contains(err.Error(), "ErrorCode 208: notes") {
		t.Fatalf("CSV file rows must not leak into error detail: %v", err)
	}
}
