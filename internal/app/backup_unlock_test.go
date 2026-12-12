package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func warmupTestJob(t *testing.T, app *application, udid string, automatic bool, online bool) *backupJob {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(nil) })
	job := &backupJob{
		id:        "bkp-warmup",
		udid:      udid,
		automatic: automatic,
		ctx:       ctx,
		cancel:    cancel,
		device:    &device{UDID: udid, IsOnline: online, Connection: connectionTypeDesc(connectTypeNetwork)},
	}
	app.mu.Lock()
	if app.backupJobs == nil {
		app.backupJobs = make(map[string]*backupJob)
	}
	app.backupJobs[udid] = job
	app.mu.Unlock()
	return job
}

// 手动备份必须在本地准备之前访问备份服务，iOS 才会尽早提示解锁。
func TestUnlockWarmupQueriesBackupService(t *testing.T) {
	app := newApplication()
	job := warmupTestJob(t, app, "U-WARM", false, true)

	var called []string
	app.cmdRunner = func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		called = append(called, strings.Join(append([]string{name}, args...), " "))
		return []byte("false\n"), nil
	}

	<-app.beginUnlockWarmup(job)
	if len(called) != 1 {
		t.Fatalf("应只探测一次，实际 %d 次: %v", len(called), called)
	}
	line := called[0]
	for _, want := range []string{cmdIdeviceInfo, "com.apple.mobile.backup", "WillEncrypt", "-u"} {
		if !strings.Contains(line, want) {
			t.Errorf("探测命令缺少 %q: %s", want, line)
		}
	}
	if phase := app.backupProgress["U-WARM"].Phase; phase == "waiting_authorization" {
		t.Fatalf("设备已解锁时不应提示等待授权，实际 phase=%s", phase)
	}
}

// 自动备份通常在夜间，主动点亮屏幕没有意义。
func TestUnlockWarmupSkipsAutomaticBackup(t *testing.T) {
	app := newApplication()
	job := warmupTestJob(t, app, "U-AUTO", true, true)

	called := false
	app.cmdRunner = func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		called = true
		return nil, nil
	}

	<-app.beginUnlockWarmup(job)
	if called {
		t.Fatal("自动备份不应触发解锁探测")
	}
}

func TestUnlockWarmupSkipsOfflineDevice(t *testing.T) {
	app := newApplication()
	job := warmupTestJob(t, app, "U-OFF", false, false)

	called := false
	app.cmdRunner = func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		called = true
		return nil, nil
	}

	<-app.beginUnlockWarmup(job)
	if called {
		t.Fatal("离线设备不应触发解锁探测")
	}
}

// 设备明确报锁定时，页面要在本地准备期间就切到「等待手机授权」。
func TestUnlockWarmupMarksWaitingAuthorization(t *testing.T) {
	app := newApplication()
	job := warmupTestJob(t, app, "U-LOCK", false, true)

	app.cmdRunner = func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		return []byte("ERROR: Device is locked. Please unlock your device.\n"), errors.New("exit status 1")
	}

	<-app.beginUnlockWarmup(job)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.RLock()
		phase := app.backupProgress["U-LOCK"].Phase
		app.mu.RUnlock()
		if phase == "waiting_authorization" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("锁定设备应标记 waiting_authorization，实际 %q", app.backupProgress["U-LOCK"].Phase)
}

// 网络抖动等非锁定错误不能误报成「请解锁」。
func TestBackupUnlockRequiredMarkers(t *testing.T) {
	locked := []string{
		"ERROR: Device is locked",
		"Could not start backup: device locked",
		"Please unlock your device",
		"Passcode is set",
		"ERROR: PasswordProtected",
	}
	for _, detail := range locked {
		if !backupUnlockRequired(detail) {
			t.Errorf("应识别为锁定: %q", detail)
		}
	}
	for _, detail := range []string{"Could not connect to lockdownd", "timed out", ""} {
		if backupUnlockRequired(detail) {
			t.Errorf("不应识别为锁定: %q", detail)
		}
	}
}
