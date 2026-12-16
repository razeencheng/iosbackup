package app

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

	// 1. 启动 USB 时检测到外部监听者：不删 socket、不拉起 usbmuxd2、进入降级。
	err = app.StartUSBMuxD()
	if !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("StartUSBMuxD() err = %v, want errUSBMuxSocketOccupied", err)
	}
	if usbLaunches.Load() != 0 {
		t.Fatalf("bundled usbmuxd2 must not launch while socket is occupied, got %d", usbLaunches.Load())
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
		t.Fatalf("manual restart must not launch usbmuxd2 while socket is still occupied, got %d", usbLaunches.Load())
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

	// 5. 外部监听者停止但留下陈旧 ECONNREFUSED socket 后，手动重启可安全清理陈旧 socket 并恢复内置 usbmuxd2。
	_ = unixLn.Close()
	closed = true
	if err := app.RestartUSBMuxD(); err != nil {
		t.Fatalf("RestartUSBMuxD() after clearing external listener failed: %v", err)
	}
	defer app.StopUSBMuxD()
	if usbLaunches.Load() != 1 {
		t.Fatalf("expected bundled usbmuxd2 to launch once after conflict cleared, got %d", usbLaunches.Load())
	}
	if _, statErr := os.Lstat(sock); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale socket should have been cleaned before starting usbmuxd2, lstat=%v", statErr)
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
