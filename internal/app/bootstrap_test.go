package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/config"
)

func TestRunReturnsImmediatelyWhenContextIsAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("Run() did not return immediately for an already-cancelled context")
	}
}

func TestRunReportsEnglishRuntimeConfigError(t *testing.T) {
	t.Setenv("PORT", "not-a-port")
	_, configErr := loadRuntimeConfig(os.Getenv)
	if configErr == nil {
		t.Fatal("loadRuntimeConfig() unexpectedly succeeded")
	}

	err := Run(context.Background())
	want := "event=config.invalid Invalid runtime configuration: " + configErr.Error()
	if err == nil || err.Error() != want {
		t.Fatalf("Run() error = %q, want %q", err, want)
	}
	if strings.HasPrefix(err.Error(), "event=application.failed Application failed: ") {
		t.Fatalf("runtime config error gained application prefix: %q", err)
	}
}

func TestExitErrorsUseStableEnglishEvents(t *testing.T) {
	cause := errors.New("boom")
	if got := newRuntimeConfigExitError(cause).Error(); got != "event=config.invalid Invalid runtime configuration: boom" {
		t.Fatalf("runtime config exit error = %q", got)
	}
	if got := newApplicationExitError(cause).Error(); got != "event=application.failed Application failed: boom" {
		t.Fatalf("application exit error = %q", got)
	}
	wifiErr := fmt.Errorf("%w: IOSBK_WIFI_BACKEND=usbmuxd2 is no longer supported", config.ErrInvalidWiFiBackend)
	if got := newRuntimeConfigExitError(wifiErr).Error(); !strings.HasPrefix(got, "event=config.invalid_wifi_backend Invalid runtime configuration: ") {
		t.Fatalf("invalid wifi backend exit error = %q", got)
	}
}

func TestExitErrorsPreserveOriginalDiagnosticAndCause(t *testing.T) {
	cause := errors.New("open /备份/我的设备: 原始诊断")
	for _, wrap := range []func(error) error{newRuntimeConfigExitError, newApplicationExitError} {
		err := wrap(cause)
		if !errors.Is(err, cause) || !strings.HasSuffix(err.Error(), cause.Error()) {
			t.Fatalf("exit error changed the original diagnostic or cause: %v", err)
		}
	}
}

func TestHandleCLIArgs(t *testing.T) {
	var out bytes.Buffer
	handled, err := handleCLIArgs([]string{"/app/iosbackup", "--version"}, &out)
	if err != nil || !handled {
		t.Fatalf("handleCLIArgs(--version) = handled:%v err:%v, want true/nil", handled, err)
	}
	if got, want := out.String(), buildinfo.Version+"\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}

	for _, args := range [][]string{
		{"/app/iosbackup"},
		{"/app/iosbackup", "--version", "extra"},
		{"/app/iosbackup", "--help"},
	} {
		out.Reset()
		handled, err := handleCLIArgs(args, &out)
		if err != nil || handled || out.Len() != 0 {
			t.Fatalf("handleCLIArgs(%v) = handled:%v err:%v out:%q, want false/nil/empty", args, handled, err, out.String())
		}
	}
}

func TestRunVersionFlagExitsWithoutBootingService(t *testing.T) {
	// 即便存在非法运行环境变量，--version 也必须只读打印版本并立即退出，不启动服务。
	t.Setenv("PORT", "not-a-port")
	origArgs := os.Args
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Args = origArgs
		os.Stdout = origStdout
		_ = r.Close()
		_ = w.Close()
	})
	os.Args = []string{"/app/iosbackup", "--version"}
	os.Stdout = w

	runErr := Run(context.Background())
	_ = w.Close()
	os.Stdout = origStdout
	data, readErr := io.ReadAll(r)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if runErr != nil {
		t.Fatalf("Run(--version) failed: %v", runErr)
	}
	if got, want := string(data), buildinfo.Version+"\n"; got != want {
		t.Fatalf("Run(--version) stdout = %q, want %q", got, want)
	}
}

func TestRunClosesNotificationManagerOnConfigLoadFailure(t *testing.T) {
	t.Cleanup(func() { applyRuntimeConfig(defaultRuntimeConfig()) })
	base := t.TempDir()
	configsDir := filepath.Join(base, "configs")
	backupsDir := filepath.Join(base, "backups")
	if err := os.MkdirAll(configsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configsDir, "backup_configs.json"), []byte(`{"broken`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = configsDir
	cfg.BackupsRoot = backupsDir

	// 预热一次消除一次性初始化带来的基线漂移。
	if err := run(context.Background(), cfg); err == nil {
		t.Fatal("expected corrupt config to fail run()")
	}
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		if err := run(context.Background(), cfg); err == nil {
			t.Fatalf("iteration %d: expected corrupt config to fail run()", i)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("notification workers leaked across failed run() calls: before=%d after=%d", before, after)
	}
}
