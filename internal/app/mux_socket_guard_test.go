package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestIsExactMountPoint(t *testing.T) {
	mountinfo := []byte(strings.Join([]string{
		"100 90 0:42 / /var/run rw,nosuid,nodev - tmpfs tmpfs rw,size=16384k,mode=755",
		"101 100 0:25 /usbmuxd /var/run/usbmuxd rw,nosuid - tmpfs tmpfs rw",
		"102 90 0:25 /dir\\040name/usbmuxd /tmp/dir\\040name/usbmuxd rw - tmpfs tmpfs rw",
	}, "\n"))

	if !isExactMountPoint(mountinfo, "/var/run/usbmuxd") {
		t.Fatal("expected exact bind mount /var/run/usbmuxd to match")
	}
	if isExactMountPoint(mountinfo, "/var/run/other.sock") {
		t.Fatal("parent tmpfs mount /var/run must not match child socket path")
	}
	if !isExactMountPoint(mountinfo, "/tmp/dir name/usbmuxd") {
		t.Fatal("expected escaped mountinfo path with spaces to match")
	}

	// 验证父目录为符号链接（例如 /var/run -> /run）时仍能精确识别。
	root := t.TempDir()
	realDir := filepath.Join(root, "run")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "var-run")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	resolvedRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	resolvedMountinfo := []byte("200 1 0:25 /usbmuxd " + filepath.Join(resolvedRealDir, "usbmuxd") + " rw - tmpfs tmpfs rw\n")
	if !isExactMountPoint(resolvedMountinfo, filepath.Join(linkDir, "usbmuxd")) {
		t.Fatal("expected symlinked parent path to match resolved mountinfo entry")
	}
}

// shortTempSocketPath 创建短路径临时目录，避免 macOS 上 t.TempDir() 超过 sun_path 104 字节上限。
func shortTempSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "iosbk-mux-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "usbmuxd")
}

func TestInspectUSBMuxdSocket(t *testing.T) {
	ctx := context.Background()

	t.Run("missing path is clean", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		res := inspectUSBMuxdSocket(ctx, sock, nil)
		if res.Conflict != usbSocketConflictNone || res.RemoveStale {
			t.Fatalf("unexpected probe result for missing path: %+v", res)
		}
	})

	t.Run("exact mount point conflicts without removal", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		// 即使是已关闭的陈旧 socket，只要是精确挂载点就绝不能允许清理。
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		mountinfo := []byte("101 100 0:25 /usbmuxd " + sock + " rw - tmpfs tmpfs rw\n")
		res := inspectUSBMuxdSocket(ctx, sock, mountinfo)
		if res.Conflict != usbSocketConflictMountPoint || res.RemoveStale {
			t.Fatalf("expected mount_point conflict without RemoveStale, got %+v", res)
		}
	})

	t.Run("active listener conflicts and stays untouched", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		res := inspectUSBMuxdSocket(ctx, sock, nil)
		if res.Conflict != usbSocketConflictActiveListener || res.RemoveStale {
			t.Fatalf("expected active_listener conflict, got %+v", res)
		}
		if _, err := os.Lstat(sock); err != nil {
			t.Fatalf("active listener socket disappeared: %v", err)
		}
	})

	t.Run("stale socket allows safe removal", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		res := inspectUSBMuxdSocket(ctx, sock, nil)
		if res.Conflict != usbSocketConflictNone || !res.RemoveStale {
			t.Fatalf("expected stale socket to allow RemoveStale, got %+v", res)
		}
	})

	t.Run("unexpected file types conflict without removal", func(t *testing.T) {
		dir := t.TempDir()
		regular := filepath.Join(dir, "regular")
		if err := os.WriteFile(regular, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		subdir := filepath.Join(dir, "subdir")
		if err := os.MkdirAll(subdir, 0755); err != nil {
			t.Fatal(err)
		}
		symlink := filepath.Join(dir, "symlink")
		if err := os.Symlink(regular, symlink); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{regular, subdir, symlink} {
			res := inspectUSBMuxdSocket(ctx, p, nil)
			if res.Conflict != usbSocketConflictUnexpectedType || res.RemoveStale {
				t.Fatalf("path %s: expected unexpected_file_type conflict, got %+v", p, res)
			}
		}
	})
}

func TestStartUSBMuxDDegradesOnExternalActiveSocket(t *testing.T) {
	previousLevel, previousWriter := currentLogLevel, log.Writer()
	t.Cleanup(func() {
		currentLogLevel = previousLevel
		log.SetOutput(previousWriter)
	})
	currentLogLevel = logLevelWarn
	var logs bytes.Buffer
	log.SetOutput(&logs)

	sock := shortTempSocketPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	unixLn := ln.(*net.UnixListener)
	unixLn.SetUnlinkOnClose(false)
	closed := false
	defer func() {
		if !closed {
			_ = unixLn.Close()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.usbSocketPath = sock
	app.watchdogBaseDelay = 10 * time.Millisecond
	app.devices["USB-DEV"] = &device{UDID: "USB-DEV", Name: "USB Phone", Connection: connectTypeUSB, IsOnline: true}
	app.devices["WIFI-DEV"] = &device{UDID: "WIFI-DEV", Name: "WiFi Phone", Connection: connectTypeNetwork, IsOnline: true}

	var usbLaunches, wifiLaunches atomic.Int32
	var usbScans, wifiScans atomic.Int32
	app.muxProcFactory = func(pctx context.Context, name string, _ ...string) muxProcess {
		if name == cmdUSBMuxd {
			usbLaunches.Add(1)
		} else if name == cmdNetmuxd {
			wifiLaunches.Add(1)
		}
		return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
	}
	app.cmdRunner = func(_ context.Context, name string, args, _ []string) ([]byte, error) {
		if name != cmdIdeviceID {
			return []byte("Phone"), nil
		}
		for _, a := range args {
			if a == "-n" {
				wifiScans.Add(1)
				return []byte("WIFI-DEV (network)\n"), nil
			}
		}
		usbScans.Add(1)
		return []byte("USB-DEV (usb)\n"), nil
	}

	// 1. 启动 USB 时检测到外部监听者：不删 socket、不拉起 usbmuxd、进入降级。
	err = app.StartUSBMuxD()
	if !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("StartUSBMuxD() err = %v, want errUSBMuxSocketOccupied", err)
	}
	if usbLaunches.Load() != 0 {
		t.Fatalf("bundled usbmuxd must not launch while socket is occupied, got %d", usbLaunches.Load())
	}
	if _, statErr := os.Lstat(sock); statErr != nil {
		t.Fatalf("external socket must not be removed: %v", statErr)
	}
	if conn, dialErr := net.DialTimeout("unix", sock, time.Second); dialErr != nil {
		t.Fatalf("external listener must stay reachable: %v", dialErr)
	} else {
		_ = conn.Close()
	}
	if !strings.Contains(logs.String(), "ERROR SYSTEM: event=usb.socket_occupied") {
		t.Fatalf("expected WARN/ERROR-visible socket_occupied log, got: %s", logs.String())
	}

	services := app.connectionServicesUnsafe()
	if services[0].Connection != "usb" || services[0].Health != "unhealthy" || services[0].Recovery != "manual_required" || services[0].ErrorCode != connectionErrSocketOccupied {
		t.Fatalf("unexpected degraded USB service status: %+v", services[0])
	}

	// 2. USB 扫描必须跳过 idevice_id（绝不隐式探测外部 socket），且自动恢复循环不再尝试重启 USB。
	usbResult := app.scanConnection(ctx, connectionUSB, false)
	if !errors.Is(usbResult.err, errUSBMuxSocketOccupied) || usbResult.code != connectionErrSocketOccupied {
		t.Fatalf("unexpected USB scan result during conflict: %+v", usbResult)
	}
	if usbScans.Load() != 0 {
		t.Fatalf("USB scan must not invoke idevice_id during conflict, got %d calls", usbScans.Load())
	}
	if due := app.dueConnectionRecovery(app.nowTime().Add(time.Hour)); len(due) != 0 {
		t.Fatalf("degraded USB must not schedule automatic recovery, got %v", due)
	}

	// 3. Wi-Fi（netmuxd）与 RefreshDevices 继续独立工作。
	if err := app.StartNetmuxd(); err != nil {
		t.Fatalf("StartNetmuxd() failed: %v", err)
	}
	defer app.StopNetmuxd()
	// 等待测试 fake netmuxd 完成首次启动代次登记，避免与随后的 RefreshDevices 发生代次竞态。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.RLock()
		gen := app.connectionServices[connectionWiFi].generation
		app.mu.RUnlock()
		if gen >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := app.RefreshDevices(); err != nil {
		t.Fatalf("RefreshDevices() should succeed when Wi-Fi is healthy and USB is intentionally degraded: %v", err)
	}
	if wifiScans.Load() == 0 || usbScans.Load() != 0 {
		t.Fatalf("expected Wi-Fi scans only (wifi=%d, usb=%d)", wifiScans.Load(), usbScans.Load())
	}
	app.mu.RLock()
	usbAdm := app.connectionAdmissionUnsafe(app.devices["USB-DEV"])
	wifiAdm := app.connectionAdmissionUnsafe(app.devices["WIFI-DEV"])
	usbUnknown := app.devices["USB-DEV"].PresenceUnknown
	wifiOnline := app.devices["WIFI-DEV"].IsOnline && !app.devices["WIFI-DEV"].PresenceUnknown
	app.mu.RUnlock()
	if usbAdm == nil || !usbUnknown {
		t.Fatalf("USB device should remain unavailable/unknown during conflict: adm=%v unknown=%v", usbAdm, usbUnknown)
	}
	if wifiAdm != nil || !wifiOnline {
		t.Fatalf("Wi-Fi device should stay online and admitted while USB is degraded: adm=%v online=%v", wifiAdm, wifiOnline)
	}

	// 4. 冲突仍存在时手动点击「重启连接服务」：USB 保持安全降级且不删外部 socket，Wi-Fi 照常重启并验证成功。
	prevWiFiLaunches := wifiLaunches.Load()
	err = app.restartConnectionsSync([]int{connectionUSB, connectionWiFi})
	if !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("manual restart during active conflict got err=%v, want errUSBMuxSocketOccupied", err)
	}
	if usbLaunches.Load() != 0 {
		t.Fatalf("manual restart must not launch usbmuxd while socket is still occupied, got %d", usbLaunches.Load())
	}
	if wifiLaunches.Load() <= prevWiFiLaunches {
		t.Fatalf("manual restart should still restart netmuxd (before=%d after=%d)", prevWiFiLaunches, wifiLaunches.Load())
	}
	services = app.connectionServicesUnsafe()
	if services[0].Recovery != "manual_required" || services[0].ErrorCode != connectionErrSocketOccupied || services[0].NextAttempt != "" {
		t.Fatalf("USB must keep manual_required/socket_occupied without backoff timer: %+v", services[0])
	}
	if services[1].Health != "healthy" || services[1].Recovery != "idle" {
		t.Fatalf("Wi-Fi should recover cleanly during manual restart: %+v", services[1])
	}

	// 5. 外部监听者停止但留下陈旧 ECONNREFUSED socket 后，手动重启可安全清理陈旧 socket 并恢复内置 usbmuxd。
	_ = unixLn.Close()
	closed = true
	if err := app.RestartUSBMuxD(); err != nil {
		t.Fatalf("RestartUSBMuxD() after clearing external listener failed: %v", err)
	}
	defer app.StopUSBMuxD()
	if usbLaunches.Load() != 1 {
		t.Fatalf("expected bundled usbmuxd to launch once after conflict cleared, got %d", usbLaunches.Load())
	}
	if _, statErr := os.Lstat(sock); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale socket should have been cleaned before starting usbmuxd, lstat=%v", statErr)
	}
	services = app.connectionServicesUnsafe()
	if services[0].Health != "healthy" || services[0].Recovery != "idle" || services[0].ErrorCode != "" {
		t.Fatalf("USB should be healthy/idle after recovery: %+v", services[0])
	}
}

type errFakeMuxProc struct {
	ctx      context.Context
	released chan struct{}
	mu       sync.Mutex
	waitErr  error
}

func (f *errFakeMuxProc) Start() error { return nil }

func (f *errFakeMuxProc) Wait() error {
	select {
	case <-f.ctx.Done():
		return f.ctx.Err()
	case <-f.released:
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.waitErr
	}
}

func (f *errFakeMuxProc) crash(err error) {
	f.mu.Lock()
	f.waitErr = err
	f.mu.Unlock()
	close(f.released)
}

func TestSuperviseMuxLogsExitErrorAndStopsOnExternalTakeover(t *testing.T) {
	previousLevel, previousWriter := currentLogLevel, log.Writer()
	t.Cleanup(func() {
		currentLogLevel = previousLevel
		log.SetOutput(previousWriter)
	})
	currentLogLevel = logLevelWarn
	var logs bytes.Buffer
	log.SetOutput(&logs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.watchdogBaseDelay = 10 * time.Millisecond

	var guardCalls atomic.Int32
	app.usbSocketGuard = func(context.Context, string) usbSocketProbeResult {
		if guardCalls.Add(1) == 1 {
			return usbSocketProbeResult{}
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictActiveListener,
			Detail:   "external host daemon started",
		}
	}

	var mu sync.Mutex
	var firstProc *errFakeMuxProc
	var launches atomic.Int32
	app.muxProcFactory = func(pctx context.Context, _ string, _ ...string) muxProcess {
		launches.Add(1)
		p := &errFakeMuxProc{ctx: pctx, released: make(chan struct{})}
		mu.Lock()
		firstProc = p
		mu.Unlock()
		return p
	}

	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("initial StartUSBMuxD() failed: %v", err)
	}
	defer app.StopUSBMuxD()

	// 等待首次进程拉起并模拟非零退出错误。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		p := firstProc
		mu.Unlock()
		if p != nil {
			p.crash(errors.New("exit status 1"))
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// supervisor 应在下一次重启前发现外部接管并停止崩溃循环。
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.usbMuxLifecycleMu.Lock()
		state := app.usbMuxState
		app.usbMuxLifecycleMu.Unlock()
		if state == muxStopped {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	app.usbMuxLifecycleMu.Lock()
	state := app.usbMuxState
	app.usbMuxLifecycleMu.Unlock()
	if state != muxStopped {
		t.Fatalf("supervisor should stop on external socket takeover, state=%v", state)
	}
	if launches.Load() != 1 {
		t.Fatalf("supervisor must not respawn after external takeover, launches=%d", launches.Load())
	}
	logText := logs.String()
	if !strings.Contains(logText, "event=service.exited service=usbmuxd error=exit status 1") {
		t.Fatalf("expected service.exited log with exit error, got: %s", logText)
	}
	if !strings.Contains(logText, "event=usb.socket_occupied") {
		t.Fatalf("expected usb.socket_occupied log after takeover, got: %s", logText)
	}
}

func TestUSBMuxConflictNeverBecomesWaitingBusyOrBlocksWiFiCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.usbSocketGuard = func(context.Context, string) usbSocketProbeResult {
		return usbSocketProbeResult{Conflict: usbSocketConflictMountPoint, Detail: "exact bind mount"}
	}
	app.muxProcFactory = func(pctx context.Context, _ string, _ ...string) muxProcess {
		return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
	}

	var cmdCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, _ string, _ []string, _ []string) ([]byte, error) {
		cmdCalls.Add(1)
		return []byte("ok"), nil
	}

	if err := app.StartUSBMuxD(); !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("StartUSBMuxD() = %v, want errUSBMuxSocketOccupied", err)
	}

	// 模拟有在途任务使 connectionBusyUnsafe()==true 时，自动恢复准入不得把 socket_occupied 覆写为 waiting_busy。
	releaseTask, err := app.beginConnectionCommand()
	if err != nil {
		t.Fatalf("beginConnectionCommand() failed: %v", err)
	}
	defer releaseTask()

	if err := app.reserveConnectionRecovery([]int{connectionUSB}, false); !errors.Is(err, errConnectionUnavailable) {
		t.Fatalf("reserveConnectionRecovery() = %v, want errConnectionUnavailable", err)
	}
	services := app.connectionServicesUnsafe()
	if services[0].Recovery != "manual_required" || services[0].ErrorCode != connectionErrSocketOccupied {
		t.Fatalf("socket_occupied must stay manual_required even when busy, got %+v", services[0])
	}

	// 全局准入对健康 Wi-Fi 设备必须仍可用，且本地 USB 命令被直接阻断不访问外部 socket。
	app.mu.Lock()
	app.connectionServices[connectionWiFi].scan = connectionScan{sequence: 1, generation: app.connectionServices[connectionWiFi].generation, completed: app.nowTime()}
	app.connectionServices[connectionWiFi].health = "healthy"
	wifiDev := &device{UDID: "WIFI-DEV", Connection: connectTypeNetwork, IsOnline: true}
	usbDev := &device{UDID: "USB-DEV", Connection: connectTypeUSB, IsOnline: true}
	wifiAdmErr := app.connectionAdmissionUnsafe(wifiDev)
	app.mu.Unlock()
	if wifiAdmErr != nil {
		t.Fatalf("Wi-Fi admission must remain open while USB is socket_occupied: %v", wifiAdmErr)
	}

	if _, err := app.runIdeviceCmd(ctx, cmdKindShort, usbDev, cmdIdeviceInfo, "-k", "DeviceName"); !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("local USB command must fail fast with errUSBMuxSocketOccupied, got %v", err)
	}
	if cmdCalls.Load() != 0 {
		t.Fatalf("blocked USB command must not invoke cmdRunner, calls=%d", cmdCalls.Load())
	}
	if _, err := app.runIdeviceCmd(ctx, cmdKindShort, wifiDev, cmdIdeviceInfo, "-k", "DeviceName"); err != nil {
		t.Fatalf("Wi-Fi command should still execute while USB is degraded: %v", err)
	}
	if cmdCalls.Load() != 1 {
		t.Fatalf("expected Wi-Fi command to execute once, calls=%d", cmdCalls.Load())
	}
}

func TestSuperviseMuxDetectsTakeoverImmediatelyBeforeBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	// 故意设置很长的退避延迟：若在退避后才探测，该测试会在 500ms 内超时失败。
	app.watchdogBaseDelay = 10 * time.Second

	var guardCalls atomic.Int32
	app.usbSocketGuard = func(context.Context, string) usbSocketProbeResult {
		if guardCalls.Add(1) == 1 {
			return usbSocketProbeResult{}
		}
		return usbSocketProbeResult{Conflict: usbSocketConflictActiveListener, Detail: "host takeover"}
	}
	var proc *errFakeMuxProc
	var mu sync.Mutex
	app.muxProcFactory = func(pctx context.Context, _ string, _ ...string) muxProcess {
		p := &errFakeMuxProc{ctx: pctx, released: make(chan struct{})}
		mu.Lock()
		proc = p
		mu.Unlock()
		return p
	}
	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("StartUSBMuxD() failed: %v", err)
	}
	defer app.StopUSBMuxD()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		p := proc
		mu.Unlock()
		if p != nil {
			p.crash(errors.New("exit status 1"))
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 必须在远短于 10s 退避的时间内立即切入 socket_occupied 并退出 supervisor。
	deadline = time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		app.usbMuxLifecycleMu.Lock()
		state := app.usbMuxState
		app.usbMuxLifecycleMu.Unlock()
		if state == muxStopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	app.usbMuxLifecycleMu.Lock()
	state := app.usbMuxState
	app.usbMuxLifecycleMu.Unlock()
	if state != muxStopped {
		t.Fatalf("expected immediate stop before 10s backoff, state=%v", state)
	}
	services := app.connectionServicesUnsafe()
	if services[0].ErrorCode != connectionErrSocketOccupied || services[0].Recovery != "manual_required" {
		t.Fatalf("expected immediate socket_occupied degradation, got %+v", services[0])
	}
}

func TestInspectUSBMuxdSocketRejectsNonDirParent(t *testing.T) {
	fileAsParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsParent, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	res := inspectUSBMuxdSocket(context.Background(), filepath.Join(fileAsParent, "usbmuxd"), nil)
	if res.Conflict == usbSocketConflictNone {
		t.Fatalf("expected conflict when socket parent is a regular file, got %+v", res)
	}
}

// TestHelperProcessUSBMuxdPIDLock 在独立子进程中持有真实 POSIX fcntl(F_SETLK) 写锁，
// 避免同进程内 F_GETLK 恒返 F_UNLCK 造成假通过。
func TestHelperProcessUSBMuxdPIDLock(t *testing.T) {
	if os.Getenv("IOSBK_TEST_PIDLOCK_HELPER") != "1" {
		return
	}
	pidPath := os.Getenv("IOSBK_TEST_PIDLOCK_PATH")
	fd, err := syscall.Open(pidPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open pidfile failed: %v\n", err)
		os.Exit(2)
	}
	flock := syscall.Flock_t{
		Type:   syscall.F_WRLCK,
		Whence: io.SeekStart,
		Start:  0,
		Len:    0,
	}
	if err := syscall.FcntlFlock(uintptr(fd), syscall.F_SETLK, &flock); err != nil {
		fmt.Fprintf(os.Stderr, "F_SETLK failed: %v\n", err)
		os.Exit(3)
	}
	_, _ = syscall.Write(fd, []byte(fmt.Sprintf("%d\n", os.Getpid())))
	fmt.Fprintf(os.Stdout, "LOCKED %d\n", os.Getpid())
	_, _ = io.ReadAll(os.Stdin)
	_ = syscall.Close(fd)
	os.Exit(0)
}

func startPIDLockHelper(t *testing.T, pidPath string) (int, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcessUSBMuxdPIDLock$")
	cmd.Env = append(os.Environ(),
		"IOSBK_TEST_PIDLOCK_HELPER=1",
		"IOSBK_TEST_PIDLOCK_PATH="+pidPath,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pidlock helper failed: %v", err)
	}
	stop := func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		stop()
		t.Fatalf("helper failed to signal lock: %v stderr=%s", err, stderr.String())
	}
	fields := strings.Fields(line)
	if len(fields) != 2 || fields[0] != "LOCKED" {
		stop()
		t.Fatalf("unexpected helper handshake: %q stderr=%s", line, stderr.String())
	}
	pid, err := strconv.Atoi(fields[1])
	if err != nil || pid <= 0 {
		stop()
		t.Fatalf("invalid helper pid in %q: %v", line, err)
	}
	t.Cleanup(stop)
	return pid, stop
}

func newPIDGuardTestApp(t *testing.T, sock, pidPath string, factory func(context.Context, string, ...string) muxProcess) *application {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.usbSocketPath = sock
	app.usbPIDFilePath = pidPath
	app.readMountInfo = func() ([]byte, error) { return nil, nil }
	app.muxProcFactory = factory
	return app
}

func newMockUSBMuxApp(t *testing.T, backoff time.Duration, factory func(context.Context, string, ...string) muxProcess) *application {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.watchdogBaseDelay = backoff
	app.usbSocketGuard = func(context.Context, string) usbSocketProbeResult { return usbSocketProbeResult{} }
	app.muxProcFactory = factory
	return app
}

func TestInspectUSBMuxdPIDFilePOSIXLockAndPreservation(t *testing.T) {
	t.Run("external fcntl lock without socket degrades without modifying pidfile", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		pidPath := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		helperPID, _ := startPIDLockHelper(t, pidPath)
		origInfo, err := os.Lstat(pidPath)
		if err != nil {
			t.Fatal(err)
		}

		var launches atomic.Int32
		app := newPIDGuardTestApp(t, sock, pidPath, func(pctx context.Context, _ string, _ ...string) muxProcess {
			launches.Add(1)
			return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
		})
		if err := app.StartUSBMuxD(); !errors.Is(err, errUSBMuxSocketOccupied) {
			t.Fatalf("StartUSBMuxD() = %v, want errUSBMuxSocketOccupied", err)
		}
		if launches.Load() != 0 || app.usbMuxConflictKind != usbSocketConflictPIDLock {
			t.Fatalf("launches=%d kind=%q (holder pid=%d), want 0/%q", launches.Load(), app.usbMuxConflictKind, helperPID, usbSocketConflictPIDLock)
		}
		if afterInfo, err := os.Lstat(pidPath); err != nil || !os.SameFile(origInfo, afterInfo) {
			t.Fatalf("external pidfile must stay untouched: err=%v", err)
		}
	})

	t.Run("external fcntl lock with stale socket leaves both socket and pidfile untouched", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()
		sockInfo, err := os.Lstat(sock)
		if err != nil {
			t.Fatal(err)
		}

		pidPath := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		startPIDLockHelper(t, pidPath)
		app := newPIDGuardTestApp(t, sock, pidPath, func(pctx context.Context, _ string, _ ...string) muxProcess {
			t.Fatal("must not launch bundled usbmuxd when pidfile lock is held")
			return &fakeMuxProc{ctx: pctx}
		})
		if err := app.StartUSBMuxD(); !errors.Is(err, errUSBMuxSocketOccupied) {
			t.Fatalf("StartUSBMuxD() = %v, want errUSBMuxSocketOccupied", err)
		}
		if afterSock, err := os.Lstat(sock); err != nil || !os.SameFile(sockInfo, afterSock) {
			t.Fatalf("socket owned by locked external instance must not be unlinked: err=%v", err)
		}
	})

	t.Run("pidfile guard recognizes own child PID lock as OwnProcessStopping", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		pidPath := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		helperPID, _ := startPIDLockHelper(t, pidPath)
		if probe := inspectUSBMuxdSocketAndPID(context.Background(), sock, pidPath, nil, helperPID); !probe.OwnProcessStopping || probe.Conflict != usbSocketConflictNone {
			t.Fatalf("inspectUSBMuxdSocketAndPID(ownChildPID=%d) = %+v", helperPID, probe)
		}
	})

	t.Run("unlocked stale pidfile is NOT unlinked by Go guard", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		pidPath := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		if err := os.WriteFile(pidPath, []byte("99999\n"), 0600); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(pidPath)
		if err != nil {
			t.Fatal(err)
		}
		app := newPIDGuardTestApp(t, sock, pidPath, func(pctx context.Context, _ string, _ ...string) muxProcess {
			return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
		})
		if err := app.StartUSBMuxD(); err != nil {
			t.Fatalf("StartUSBMuxD() failed: %v", err)
		}
		defer app.StopUSBMuxD()
		if afterInfo, err := os.Lstat(pidPath); err != nil || !os.SameFile(origInfo, afterInfo) {
			t.Fatalf("Go guard must never unlink pidfile: err=%v", err)
		}
	})

	t.Run("pidfile mount point, symlink, directory, FIFO, and mountinfo read error all degrade conservatively", func(t *testing.T) {
		dir := t.TempDir()
		pidMount := filepath.Join(dir, "mounted.pid")
		if err := os.WriteFile(pidMount, []byte("1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		mountinfo := []byte("200 100 0:25 /usbmuxd.pid " + pidMount + " rw - tmpfs tmpfs rw\n")
		if res := inspectUSBMuxdPIDFile(pidMount, mountinfo, 0); res.Conflict != usbSocketConflictMountPoint {
			t.Fatalf("pidfile bind mount = %+v, want mount_point", res)
		}

		symlinkPID, dirPID, fifoPID := filepath.Join(dir, "link.pid"), filepath.Join(dir, "dir.pid"), filepath.Join(dir, "fifo.pid")
		if err := os.Symlink(pidMount, symlinkPID); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dirPID, 0700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(fifoPID, 0600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{symlinkPID, dirPID} {
			if res := inspectUSBMuxdPIDFile(p, nil, 0); res.Conflict != usbSocketConflictUnexpectedType {
				t.Fatalf("%s = %+v, want unexpected_file_type", p, res)
			}
		}
		done := make(chan usbSocketProbeResult, 1)
		go func() { done <- inspectUSBMuxdPIDFile(fifoPID, nil, 0) }()
		select {
		case res := <-done:
			if res.Conflict != usbSocketConflictUnexpectedType {
				t.Fatalf("FIFO pidfile = %+v, want unexpected_file_type", res)
			}
		case <-time.After(time.Second):
			t.Fatal("inspectUSBMuxdPIDFile blocked on FIFO")
		}

		app := newApplication()
		app.usbSocketPath = shortTempSocketPath(t)
		app.readMountInfo = func() ([]byte, error) { return nil, errors.New("mountinfo unreadable") }
		if _, probe, _ := app.probeUSBMuxSocket(context.Background()); probe.Conflict != usbSocketConflictInspectFailed {
			t.Fatalf("mountinfo failure = %+v, want inspect_failed", probe)
		}
	})
}

func TestSuperviseMuxBlocksLocalUSBDuringBackoffWhileWiFiAndRemoteStayOpen(t *testing.T) {
	var mu sync.Mutex
	var firstProc *errFakeMuxProc
	app := newMockUSBMuxApp(t, 10*time.Second, func(pctx context.Context, _ string, _ ...string) muxProcess {
		p := &errFakeMuxProc{ctx: pctx, released: make(chan struct{})}
		mu.Lock()
		firstProc = p
		mu.Unlock()
		return p
	})
	app.remoteSocketPath = "/tmp/iosbk-remote-backoff-test"
	var cmdCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, _ string, _, _ []string) ([]byte, error) {
		cmdCalls.Add(1)
		return []byte("ok"), nil
	}
	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("StartUSBMuxD() failed: %v", err)
	}
	defer app.StopUSBMuxD()

	waitFor(t, func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.usbMuxProcessUp && app.connectionServices[connectionUSB].generation >= 1
	}, 2*time.Second)

	app.mu.Lock()
	genWhileRunning := app.connectionServices[connectionUSB].generation
	usbDev := &device{UDID: "USB-1", Connection: connectTypeUSB, IsOnline: true}
	wifiDev := &device{UDID: "WIFI-1", Connection: connectTypeNetwork, IsOnline: true}
	remDev := &device{UDID: "REM-1", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.devices["USB-1"], app.devices["WIFI-1"], app.devices["REM-1"] = usbDev, wifiDev, remDev
	app.mu.Unlock()

	mu.Lock()
	firstProc.crash(errors.New("exit status 2"))
	mu.Unlock()

	waitFor(t, func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return !app.usbMuxProcessUp && app.connectionServices[connectionUSB].generation > genWhileRunning && app.devices["USB-1"].PresenceUnknown
	}, 2*time.Second)

	if _, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, usbDev, cmdIdeviceInfo, "-k", "DeviceName"); !errors.Is(err, errConnectionUnavailable) {
		t.Fatalf("local USB cmd during backoff = %v", err)
	}
	if res := app.scanConnection(app.rootCtx, connectionUSB, false); !errors.Is(res.err, errConnectionUnavailable) || res.code != "service_not_running" {
		t.Fatalf("local USB scan during backoff = %+v", res)
	}
	if bk := app.runBackupCommandOutcome(app.rootCtx, func(error) {}, usbDev, "sess-backoff", t.TempDir()); !errors.Is(bk.Err, errConnectionUnavailable) {
		t.Fatalf("local USB backup during backoff = %v", bk.Err)
	}
	if cmdCalls.Load() != 0 {
		t.Fatalf("blocked local USB ops invoked cmdRunner %d times", cmdCalls.Load())
	}
	if _, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, wifiDev, cmdIdeviceInfo, "-k", "DeviceName"); err != nil {
		t.Fatalf("Wi-Fi command failed during USB backoff: %v", err)
	}
	if _, err := app.runIdeviceCmd(app.rootCtx, cmdKindShort, remDev, cmdIdeviceInfo, "-k", "DeviceName"); err != nil {
		t.Fatalf("remote USB command failed during local USB backoff: %v", err)
	}
	app.mu.RLock()
	wifiUnknown, remUnknown := app.devices["WIFI-1"].PresenceUnknown, app.devices["REM-1"].PresenceUnknown
	app.mu.RUnlock()
	if cmdCalls.Load() != 2 || wifiUnknown || remUnknown {
		t.Fatalf("calls=%d wifiUnknown=%v remUnknown=%v, want 2/false/false", cmdCalls.Load(), wifiUnknown, remUnknown)
	}
}

type forceKillFakeMuxProc struct {
	errFakeMuxProc
	forced bool
}

func (f *forceKillFakeMuxProc) ForceKilled() bool { return f.forced }

func TestClassifyMuxExitDistinguishesGracefulAndForcedKill(t *testing.T) {
	for _, tc := range []struct {
		err  error
		proc muxProcess
		want string
	}{
		{nil, &fakeMuxProc{}, "graceful"},
		{context.Canceled, &fakeMuxProc{}, "graceful"},
		{exec.ErrWaitDelay, &fakeMuxProc{}, "forced_kill"},
		{errors.New("signal: killed"), &forceKillFakeMuxProc{forced: true}, "forced_kill"},
	} {
		if got := classifyMuxExit(tc.err, tc.proc); got != tc.want {
			t.Fatalf("classifyMuxExit(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := newExecCmd(ctx, "/bin/sh", "-c", "trap 'exit 0' INT; echo READY; while true; do sleep 1; done")
	cmd.SetGracefulCancel(2 * time.Second)
	stdout, err := cmd.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("child failed to start: line=%q err=%v", line, err)
	}
	cancel()
	if got := classifyMuxExit(cmd.Wait(), cmd); got != "graceful" {
		t.Fatalf("real SIGINT exit 0 classified as %q, want graceful", got)
	}
}

type stuckStopFakeMuxProc struct {
	unblock chan struct{}
	once    sync.Once
}

func (p *stuckStopFakeMuxProc) Start() error { return nil }
func (p *stuckStopFakeMuxProc) Wait() error  { <-p.unblock; return context.Canceled }
func (p *stuckStopFakeMuxProc) release()     { p.once.Do(func() { close(p.unblock) }) }

func TestStopTimeoutRecoveryEntersRetryableBackoffWithoutConsumingQuota(t *testing.T) {
	stuck := &stuckStopFakeMuxProc{unblock: make(chan struct{})}
	defer stuck.release()
	var launches atomic.Int32
	app := newMockUSBMuxApp(t, 0, func(pctx context.Context, _ string, _ ...string) muxProcess {
		if launches.Add(1) == 1 {
			return stuck
		}
		return &fakeMuxProc{ctx: pctx}
	})
	app.usbStopTimeout = 40 * time.Millisecond
	var usbScanOK atomic.Bool
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) {
		if !usbScanOK.Load() {
			return nil, errors.New("usbmuxd hung")
		}
		return nil, nil
	}
	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("StartUSBMuxD failed: %v", err)
	}
	waitFor(t, func() bool { app.mu.RLock(); defer app.mu.RUnlock(); return app.usbMuxProcessUp }, time.Second)

	app.mu.Lock()
	app.connectionServices[connectionUSB].failures = 3
	app.connectionServices[connectionUSB].code = "query_failed"
	app.connectionServices[connectionUSB].graceUntil = time.Time{}
	app.mu.Unlock()
	if err := app.reserveConnectionRecovery([]int{connectionUSB}, false); err != nil {
		t.Fatalf("reserveConnectionRecovery failed: %v", err)
	}
	if err := app.executeConnectionRecovery(app.rootCtx, []int{connectionUSB}, false); !errors.Is(err, errUSBMuxdStopping) {
		t.Fatalf("executeConnectionRecovery() = %v, want errUSBMuxdStopping", err)
	}
	app.mu.RLock()
	svc, conflict := app.connectionServices[connectionUSB], app.usbMuxConflict
	app.mu.RUnlock()
	if conflict || svc.phase != "backoff" || svc.code != "service_stopping" || len(svc.attempts) != 0 {
		t.Fatalf("stop timeout state = conflict:%v svc:%+v", conflict, svc)
	}

	usbScanOK.Store(true)
	stuck.release()
	waitFor(t, func() bool {
		app.usbMuxLifecycleMu.Lock()
		defer app.usbMuxLifecycleMu.Unlock()
		return app.usbMuxState == muxStopped
	}, time.Second)
	if err := app.RestartUSBMuxD(); err != nil {
		t.Fatalf("RestartUSBMuxD failed: %v", err)
	}
	defer app.StopUSBMuxD()
	if launches.Load() < 2 {
		t.Fatalf("launches=%d, want >=2", launches.Load())
	}
}

type failingStartMuxProc struct{ err error }

func (p *failingStartMuxProc) Start() error { return p.err }
func (p *failingStartMuxProc) Wait() error  { return nil }

func TestUSBMuxCrashLoopPublishesUnhealthyAndNotifiesOnce(t *testing.T) {
	t.Run("repeated proc.Start failures transition to unhealthy and notify once", func(t *testing.T) {
		var starts atomic.Int32
		app := newMockUSBMuxApp(t, 5*time.Millisecond, func(context.Context, string, ...string) muxProcess {
			starts.Add(1)
			return &failingStartMuxProc{err: errors.New("exec format error")}
		})
		sink, flush := capturePolicyNotifications(t, app)
		if err := app.StartUSBMuxD(); err != nil {
			t.Fatalf("StartUSBMuxD failed: %v", err)
		}
		waitFor(t, func() bool { return starts.Load() >= 4 }, 2*time.Second)
		app.StopUSBMuxD()
		flush()

		app.mu.RLock()
		dto := app.connectionServicesUnsafe()[connectionUSB]
		app.mu.RUnlock()
		if dto.Health != "unhealthy" || dto.ErrorCode != "service_not_running" || sink.Count() != 1 {
			t.Fatalf("dto=%+v notifications=%d, want unhealthy/service_not_running/1", dto, sink.Count())
		}
	})

	t.Run("repeated short-lived crashes accumulate failures and notify once", func(t *testing.T) {
		var crashes atomic.Int32
		app := newMockUSBMuxApp(t, 5*time.Millisecond, func(pctx context.Context, _ string, _ ...string) muxProcess {
			p := &errFakeMuxProc{ctx: pctx, released: make(chan struct{})}
			go func() { crashes.Add(1); p.crash(errors.New("exit status 1")) }()
			return p
		})
		sink, flush := capturePolicyNotifications(t, app)
		if err := app.StartUSBMuxD(); err != nil {
			t.Fatalf("StartUSBMuxD failed: %v", err)
		}
		waitFor(t, func() bool { return crashes.Load() >= 1 }, time.Second)
		app.mu.Lock()
		app.connectionServices[connectionUSB].graceUntil = time.Time{}
		app.mu.Unlock()
		waitFor(t, func() bool {
			app.mu.RLock()
			defer app.mu.RUnlock()
			s := app.connectionServices[connectionUSB]
			return s.health == "unhealthy" && s.code == "service_not_running" && s.notified
		}, 2*time.Second)
		app.StopUSBMuxD()
		flush()
		if sink.Count() != 1 {
			t.Fatalf("notifications=%d, want 1", sink.Count())
		}
	})
}
