package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"iosbackup/internal/connector"
)

func TestResolveEffectiveUSBModeAutoNeverSwitchesToExternal(t *testing.T) {
	dirInfo, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	regInfo, err := os.Stat(regPath)
	if err != nil {
		t.Fatal(err)
	}

	// auto + /dev/bus/usb 存在且为目录 -> local
	if got := resolveEffectiveUSBMode(usbModeAuto, func(path string) (os.FileInfo, error) {
		if path != defaultUSBBusPath {
			t.Fatalf("auto mode must only probe %s, got %s", defaultUSBBusPath, path)
		}
		return dirInfo, nil
	}); got != usbModeLocal {
		t.Fatalf("auto with /dev/bus/usb dir = %q, want %q", got, usbModeLocal)
	}

	// auto + /dev/bus/usb 不存在 -> disabled（严禁隐式切 external）
	if got := resolveEffectiveUSBMode(usbModeAuto, func(string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}); got != usbModeDisabled {
		t.Fatalf("auto without /dev/bus/usb = %q, want %q", got, usbModeDisabled)
	}

	// auto + /dev/bus/usb 非目录 -> disabled
	if got := resolveEffectiveUSBMode(usbModeAuto, func(string) (os.FileInfo, error) {
		return regInfo, nil
	}); got != usbModeDisabled {
		t.Fatalf("auto with non-dir /dev/bus/usb = %q, want %q", got, usbModeDisabled)
	}

	// 显式三态直接原样固化，不依赖 /dev/bus/usb 探测。
	for _, explicit := range []string{usbModeLocal, usbModeExternal, usbModeDisabled} {
		if got := resolveEffectiveUSBMode(explicit, func(string) (os.FileInfo, error) {
			t.Fatalf("explicit mode %q must not probe filesystem", explicit)
			return nil, nil
		}); got != explicit {
			t.Fatalf("explicit mode %q resolved to %q", explicit, got)
		}
	}

	// newApplication() 测试辅助默认 local，避免破坏无 /dev/bus/usb 的 macOS/CI 既有单测。
	if got := newApplication().effectiveUSBMode(); got != usbModeLocal {
		t.Fatalf("newApplication().effectiveUSBMode() = %q, want %q", got, usbModeLocal)
	}
}

func TestUSBModeDisabledShortCircuitsAllFiveEntryPointsAndPreservesRemote(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = filepath.Join(t.TempDir(), "configs")
	cfg.BackupsRoot = filepath.Join(t.TempDir(), "backups")
	cfg.USBMode = usbModeDisabled
	cfg.ConnectorEnabled = true
	app := newApplicationWithRuntime(ctx, cfg)
	app.lockdownDir = filepath.Join(t.TempDir(), "lockdown")
	app.watchdogBaseDelay = 10 * time.Millisecond

	var usbLaunches, wifiLaunches atomic.Int32
	var usbCmdCalls, wifiCmdCalls, remoteCmdCalls atomic.Int32
	app.muxProcFactory = func(pctx context.Context, name string, _ ...string) muxProcess {
		if name == cmdUSBMuxd {
			usbLaunches.Add(1)
		} else if name == cmdNetmuxd {
			wifiLaunches.Add(1)
		}
		return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
	}
	app.usbSocketGuard = func(context.Context, string) usbSocketProbeResult {
		t.Fatal("disabled mode must not probe /var/run/usbmuxd")
		return usbSocketProbeResult{}
	}
	app.cmdRunner = func(_ context.Context, name string, args, env []string) ([]byte, error) {
		if name != cmdIdeviceID {
			for _, e := range env {
				if e == "USBMUXD_SOCKET_ADDRESS=UNIX:"+app.remoteBridgeSocketPath() {
					remoteCmdCalls.Add(1)
					return []byte("RemotePhone"), nil
				}
				if e == "USBMUXD_SOCKET_ADDRESS="+netmuxdAddr {
					wifiCmdCalls.Add(1)
					return []byte("WiFiPhone"), nil
				}
			}
			usbCmdCalls.Add(1)
			return []byte("USBPhone"), nil
		}
		for _, a := range args {
			if a == "-n" {
				wifiCmdCalls.Add(1)
				return []byte("WIFI-DEV (network)\n"), nil
			}
		}
		for _, e := range env {
			if e == "USBMUXD_SOCKET_ADDRESS=UNIX:"+app.remoteBridgeSocketPath() {
				remoteCmdCalls.Add(1)
				return []byte("REM-DEV (usb)\n"), nil
			}
		}
		usbCmdCalls.Add(1)
		return []byte("USB-DEV (usb)\n"), nil
	}

	// 1. StartUSBMuxD & RestartUSBMuxD 均短路，不拉起 usbmuxd。
	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("StartUSBMuxD() in disabled mode = %v, want nil", err)
	}
	if err := app.RestartUSBMuxD(); err != nil {
		t.Fatalf("RestartUSBMuxD() in disabled mode = %v, want nil", err)
	}
	if usbLaunches.Load() != 0 {
		t.Fatalf("usbmuxd launched %d times in disabled mode", usbLaunches.Load())
	}

	// 2. connectionServicesUnsafe 上报 health=disabled, backend=disabled, recovery=idle。
	services := app.connectionServicesUnsafe()
	if len(services) != 2 || services[0].Connection != "usb" || services[0].Backend != "disabled" || services[0].Health != "disabled" || services[0].Recovery != "idle" {
		t.Fatalf("unexpected disabled USB service DTO: %+v", services)
	}

	// 3. scanConnection(connectionUSB) 短路不调用 idevice_id。
	res := app.scanConnection(ctx, connectionUSB, false)
	if res.err != nil || usbCmdCalls.Load() != 0 {
		t.Fatalf("scanConnection(USB) in disabled mode = %+v calls=%d", res, usbCmdCalls.Load())
	}

	// 4. usbMuxBlockError 与 connectionAdmissionUnsafe 阻断本地 USB，但放行 Wi-Fi 与远程连接器设备。
	localUSB := &device{UDID: "LOCAL-USB", Connection: connectTypeUSB, IsOnline: true}
	wifiDev := &device{UDID: "WIFI-DEV", Connection: connectTypeNetwork, IsOnline: true}
	remoteDev := &device{UDID: "REM-DEV", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}

	if err := app.usbMuxBlockError(localUSB); !errors.Is(err, errUSBDisabled) || !errors.Is(err, errConnectionUnavailable) {
		t.Fatalf("usbMuxBlockError(localUSB) = %v, want errUSBDisabled/errConnectionUnavailable", err)
	}
	if err := app.usbMuxBlockError(wifiDev); err != nil {
		t.Fatalf("usbMuxBlockError(wifiDev) = %v, want nil", err)
	}
	if err := app.usbMuxBlockError(remoteDev); err != nil {
		t.Fatalf("usbMuxBlockError(remoteDev) = %v, want nil", err)
	}
	if _, err := app.runIdeviceCmd(ctx, cmdKindShort, localUSB, cmdIdeviceInfo, "-k", "DeviceName"); !errors.Is(err, errUSBDisabled) {
		t.Fatalf("runIdeviceCmd(localUSB) = %v, want errUSBDisabled", err)
	}
	if usbCmdCalls.Load() != 0 {
		t.Fatalf("local USB command must not execute cmdRunner, calls=%d", usbCmdCalls.Load())
	}

	app.mu.Lock()
	if err := app.connectionAdmissionUnsafe(localUSB); !errors.Is(err, errUSBDisabled) {
		app.mu.Unlock()
		t.Fatalf("connectionAdmissionUnsafe(localUSB) = %v, want errUSBDisabled", err)
	}
	if err := app.connectionAdmissionUnsafe(wifiDev); err != nil {
		app.mu.Unlock()
		t.Fatalf("connectionAdmissionUnsafe(wifiDev) = %v, want nil", err)
	}
	if err := app.connectionAdmissionUnsafe(remoteDev); err != nil {
		app.mu.Unlock()
		t.Fatalf("connectionAdmissionUnsafe(remoteDev) = %v, want nil", err)
	}
	app.mu.Unlock()

	// 5. connectionListsUnsafe 置 valid[0]=true 且保留远程连接器设备，不让离线设备永久卡在 PresenceUnknown。
	sid, code, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.connector.ExchangeCode(code, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.connector.ReserveTunnel(token, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := app.connector.AttachTunnel(sid, nil, connector.NewBridge(filepath.Join(t.TempDir(), "r"))); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.devices["OFFLINE-PAIRED"] = &device{UDID: "OFFLINE-PAIRED", Name: "OldPhone", Connection: connectTypeUSB, IsOnline: false, PresenceUnknown: true}
	app.connectionServices[connectionRemote].scan = connectionScan{
		sequence:   1,
		generation: app.connectionServices[connectionRemote].generation,
		completed:  app.nowTime(),
		devices:    map[string]*device{"REM-DEV": cloneDevice(remoteDev)},
	}
	usbList, _, valid := app.connectionListsUnsafe()
	app.mu.Unlock()

	if !valid[connectionUSB] {
		t.Fatal("connectionListsUnsafe must set valid[connectionUSB]=true in disabled mode")
	}
	if _, ok := usbList["REM-DEV"]; !ok {
		t.Fatalf("connectionListsUnsafe must preserve remote connector devices in lists[0]: %+v", usbList)
	}

	// 启动 Wi-Fi 并执行 RefreshDevices：离线已配对设备的 PresenceUnknown 必须变为 false，且刷新成功。
	if err := app.StartNetmuxd(); err != nil {
		t.Fatal(err)
	}
	defer app.StopNetmuxd()
	waitFor(t, func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.connectionServices[connectionWiFi].generation >= 1
	}, 2*time.Second)
	if err := app.RefreshDevices(); err != nil {
		t.Fatalf("RefreshDevices() failed in disabled USB mode: %v", err)
	}
	app.mu.RLock()
	offlineDev := app.devices["OFFLINE-PAIRED"]
	remOnline := app.devices["REM-DEV"]
	wifiOnline := app.devices["WIFI-DEV"]
	app.mu.RUnlock()
	if offlineDev == nil || offlineDev.PresenceUnknown || offlineDev.IsOnline {
		t.Fatalf("offline paired device stuck in PresenceUnknown or wrong online state: %+v", offlineDev)
	}
	if remOnline == nil || !remOnline.IsOnline || !remOnline.remoteConnection {
		t.Fatalf("remote device missing or offline: %+v", remOnline)
	}
	if wifiOnline == nil || !wifiOnline.IsOnline {
		t.Fatalf("Wi-Fi device missing or offline: %+v", wifiOnline)
	}
	if usbCmdCalls.Load() != 0 {
		t.Fatalf("local USB idevice_id/ideviceinfo must never run in disabled mode, got %d", usbCmdCalls.Load())
	}

	// 6. handleRestartUSBMuxD 在 disabled 模式下仅重启 netmuxd，不拉起 usbmuxd。
	prevWiFi := wifiLaunches.Load()
	rr := httptest.NewRecorder()
	app.handleRestartUSBMuxD(rr, httptest.NewRequest(http.MethodPost, "/api/restart-usbmuxd", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("handleRestartUSBMuxD status = %d, want 200", rr.Code)
	}
	waitFor(t, func() bool { return wifiLaunches.Load() > prevWiFi }, 2*time.Second)
	if usbLaunches.Load() != 0 {
		t.Fatalf("handleRestartUSBMuxD launched usbmuxd %d times in disabled mode", usbLaunches.Load())
	}
}

func TestUSBModeExternalDoesNotSpawnBundledUSBMuxdAndRoutesCommandsToExternalSocket(t *testing.T) {
	extSocket := "/run/host-usbmuxd/usbmuxd"
	wantExternalEnv := "UNIX:" + extSocket
	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = filepath.Join(t.TempDir(), "configs")
	cfg.BackupsRoot = filepath.Join(t.TempDir(), "backups")
	cfg.USBMode = usbModeExternal
	cfg.ExternalUSBMuxdSocket = extSocket
	app := newApplicationWithRuntime(context.Background(), cfg)
	app.lockdownDir = filepath.Join(t.TempDir(), "lockdown")

	var launches atomic.Int32
	app.muxProcFactory = func(pctx context.Context, name string, _ ...string) muxProcess {
		if name == cmdUSBMuxd {
			launches.Add(1)
		}
		return &fakeMuxProc{ctx: pctx, released: make(chan struct{})}
	}
	if err := app.StartUSBMuxD(); err != nil {
		t.Fatalf("StartUSBMuxD(external) = %v, want nil", err)
	}
	if err := app.RestartUSBMuxD(); err != nil {
		t.Fatalf("RestartUSBMuxD(external) = %v, want nil", err)
	}
	if launches.Load() != 0 {
		t.Fatalf("external mode must not spawn bundled usbmuxd, launches=%d", launches.Load())
	}
	if services := app.connectionServicesUnsafe(); services[0].Backend != "external" {
		t.Fatalf("external mode backend = %q, want external", services[0].Backend)
	}

	// 验证 scanConnection(USB)、ideviceCommand(USB) 与 backupCommandEnv(USB) 均严格注入
	// USBMUXD_SOCKET_ADDRESS=UNIX:<ExternalUSBMuxdSocket>，且 Wi-Fi 与远程连接器通道严格独立无重复。
	countEnv := func(env []string, key string) (int, string) {
		prefix := key + "="
		n := 0
		val := ""
		for _, item := range env {
			if len(item) >= len(prefix) && item[:len(prefix)] == prefix {
				n++
				val = item[len(prefix):]
			}
		}
		return n, val
	}

	var scanUSBEnv, scanWiFiEnv []string
	app.cmdRunner = func(_ context.Context, _ string, args, env []string) ([]byte, error) {
		for _, a := range args {
			if a == "-n" {
				scanWiFiEnv = append([]string(nil), env...)
				return nil, nil
			}
		}
		scanUSBEnv = append([]string(nil), env...)
		return nil, nil
	}
	app.scanConnection(context.Background(), connectionUSB, false)
	app.scanConnection(context.Background(), connectionWiFi, false)
	if n, v := countEnv(scanUSBEnv, "USBMUXD_SOCKET_ADDRESS"); n != 1 || v != wantExternalEnv {
		t.Fatalf("scanConnection(USB) USBMUXD_SOCKET_ADDRESS count=%d val=%q, want 1/%q", n, v, wantExternalEnv)
	}
	if n, v := countEnv(scanWiFiEnv, "USBMUXD_SOCKET_ADDRESS"); n != 1 || v != netmuxdAddr {
		t.Fatalf("scanConnection(WiFi) USBMUXD_SOCKET_ADDRESS count=%d val=%q, want 1/%q", n, v, netmuxdAddr)
	}

	usbDev := &device{UDID: "EXT-USB-1", Connection: connectTypeUSB, IsOnline: true}
	wifiDev := &device{UDID: "WIFI-1", Connection: connectTypeNetwork, IsOnline: true}
	remoteDev := &device{UDID: "REM-1", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}

	_, cancelUSB, _, usbCmdEnv := app.ideviceCommand(context.Background(), cmdKindShort, usbDev, nil, cmdIdeviceInfo, []string{"-k", "DeviceName"})
	if cancelUSB != nil {
		cancelUSB()
	}
	_, cancelWiFi, _, wifiCmdEnv := app.ideviceCommand(context.Background(), cmdKindShort, wifiDev, nil, cmdIdeviceInfo, []string{"-k", "DeviceName"})
	if cancelWiFi != nil {
		cancelWiFi()
	}
	_, cancelRem, _, remCmdEnv := app.ideviceCommand(context.Background(), cmdKindShort, remoteDev, nil, cmdIdeviceInfo, []string{"-k", "DeviceName"})
	if cancelRem != nil {
		cancelRem()
	}

	for label, pair := range map[string]struct {
		env  []string
		want string
	}{
		"ideviceCommand(USB)":      {env: usbCmdEnv, want: wantExternalEnv},
		"ideviceCommand(WiFi)":     {env: wifiCmdEnv, want: netmuxdAddr},
		"ideviceCommand(Remote)":   {env: remCmdEnv, want: "UNIX:" + app.remoteBridgeSocketPath()},
		"backupCommandEnv(USB)":    {env: app.backupCommandEnv(usbDev), want: wantExternalEnv},
		"backupCommandEnv(WiFi)":   {env: app.backupCommandEnv(wifiDev), want: netmuxdAddr},
		"backupCommandEnv(Remote)": {env: app.backupCommandEnv(remoteDev), want: "UNIX:" + app.remoteBridgeSocketPath()},
	} {
		if n, v := countEnv(pair.env, "USBMUXD_SOCKET_ADDRESS"); n != 1 || v != pair.want {
			t.Fatalf("%s USBMUXD_SOCKET_ADDRESS count=%d val=%q, want 1/%q", label, n, v, pair.want)
		}
	}

	// 验证 external 模式下热插拔调度（scheduleLocalUSBPairing）与手动 pairDeviceInTask 均只跑 validate，绝不调用 idevicepair pair。
	var validateCalls, pairCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, bin string, args, env []string) ([]byte, error) {
		if bin == cmdIdevicePair {
			for _, a := range args {
				if a == "pair" {
					pairCalls.Add(1)
				}
				if a == "validate" {
					validateCalls.Add(1)
					if n, v := countEnv(env, "USBMUXD_SOCKET_ADDRESS"); n != 1 || v != wantExternalEnv {
						t.Errorf("external idevicepair validate env count=%d val=%q, want 1/%q", n, v, wantExternalEnv)
					}
					return []byte("ERROR: Device EXT-USB-1 is not paired with this host"), errors.New("exit status 1")
				}
			}
		}
		return nil, nil
	}
	app.mu.Lock()
	app.devices["EXT-USB-1"] = &device{UDID: "EXT-USB-1", Connection: connectTypeUSB, IsOnline: true}
	app.mu.Unlock()
	app.scheduleLocalUSBPairing([]string{"EXT-USB-1"})
	waitFor(t, func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return !app.usbPairingInFlight["EXT-USB-1"] && app.deviceOperationStates["EXT-USB-1"].PairingErrorCode == "pairing_required"
	}, 2*time.Second)
	app.pairDeviceInTask(usbDev)
	if validateCalls.Load() < 2 {
		t.Fatalf("external mode expected validate calls >= 2, got %d", validateCalls.Load())
	}
	if pairCalls.Load() != 0 {
		t.Fatalf("external mode must never invoke idevicepair pair on hotplug or manual pair, got %d calls", pairCalls.Load())
	}

	// 验证 external 模式下当外部 USB socket 失败但 Wi-Fi 健康时，refreshRecoveredConnections 能正常清除 connectionRefreshPending，
	// 不会在后续轮询中无限重放 Wi-Fi add_device 与配对校验。
	app.cmdRunner = func(_ context.Context, bin string, args, _ []string) ([]byte, error) {
		if bin == cmdIdeviceID {
			for _, a := range args {
				if a == "-n" {
					return nil, nil
				}
			}
			return []byte("ERROR: Could not connect to usbmuxd"), errors.New("exit status 1")
		}
		return nil, nil
	}
	app.mu.Lock()
	app.connectionRefreshPending = true
	app.mu.Unlock()
	app.refreshRecoveredConnections()
	app.mu.RLock()
	stillPending := app.connectionRefreshPending
	app.mu.RUnlock()
	if stillPending {
		t.Fatal("external mode with unreachable external USB socket and healthy Wi-Fi must clear connectionRefreshPending")
	}
}

func TestProbeUSBMuxSocketThreeWayAndEUIDIsolatedPIDFile(t *testing.T) {
	ctx := context.Background()

	t.Run("EUID-isolated private pidfile paths prevent 10001 <-> 0 rollback self-lock", func(t *testing.T) {
		runDir := t.TempDir()
		sock := filepath.Join(runDir, "usbmuxd")

		appNonRoot := newApplication()
		appNonRoot.usbSocketPath = sock
		appNonRoot.usbEUID = func() int { return 10001 }
		path10001 := appNonRoot.usbMuxPrivatePIDFile(sock)

		appRoot := newApplication()
		appRoot.usbSocketPath = sock
		appRoot.usbEUID = func() int { return 0 }
		path0 := appRoot.usbMuxPrivatePIDFile(sock)

		want10001 := filepath.Join(runDir, "iosbk-usb-10001", "usbmuxd.pid")
		want0 := filepath.Join(runDir, "iosbk-usb-0", "usbmuxd.pid")
		if path10001 != want10001 || path0 != want0 {
			t.Fatalf("paths = (%q, %q), want (%q, %q)", path10001, path0, want10001, want0)
		}
		if filepath.Dir(path10001) == filepath.Dir(path0) {
			t.Fatal("distinct EUIDs must never share the same private pidfile directory")
		}
	})

	t.Run("three-way probe catches host default pidfile lock even if PID equals ownChildPID", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		defaultPID := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		privatePID := filepath.Join(filepath.Dir(sock), fmt.Sprintf("iosbk-usb-%d", os.Geteuid()), "usbmuxd.pid")
		helperPID, _ := startPIDLockHelper(t, defaultPID)

		// 默认 /var/run/usbmuxd.pid 永远按 ownChildPID=0 探测：绝不能识别为自家进程或清理陈旧 socket。
		probe := inspectUSBMuxdSocketAndPIDs(ctx, sock, defaultPID, privatePID, nil, helperPID, os.Geteuid())
		if probe.Conflict != usbSocketConflictPIDLock || probe.OwnProcessStopping || probe.RemoveStale {
			t.Fatalf("default pidfile lock probe = %+v, want pid_lock with RemoveStale=false", probe)
		}
	})

	t.Run("three-way probe detects private EUID pidfile real fcntl lock for both external and own stopping child", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		euid := os.Geteuid()
		privateDir := filepath.Join(filepath.Dir(sock), fmt.Sprintf("iosbk-usb-%d", euid))
		if err := os.MkdirAll(privateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		privatePID := filepath.Join(privateDir, "usbmuxd.pid")
		defaultPID := filepath.Join(filepath.Dir(sock), "usbmuxd.pid")
		helperPID, _ := startPIDLockHelper(t, privatePID)

		// 1. 他进程持锁 -> pid_lock 且 RemoveStale=false。
		extProbe := inspectUSBMuxdSocketAndPIDs(ctx, sock, defaultPID, privatePID, nil, helperPID+999, euid)
		if extProbe.Conflict != usbSocketConflictPIDLock || extProbe.RemoveStale {
			t.Fatalf("external lock on private pidfile = %+v, want pid_lock/RemoveStale=false", extProbe)
		}

		// 2. 自家停止超时子进程持锁 -> OwnProcessStopping=true、Conflict=none、RemoveStale=false。
		ownProbe := inspectUSBMuxdSocketAndPIDs(ctx, sock, defaultPID, privatePID, nil, helperPID, euid)
		if !ownProbe.OwnProcessStopping || ownProbe.Conflict != usbSocketConflictNone || ownProbe.RemoveStale {
			t.Fatalf("own child lock on private pidfile = %+v, want OwnProcessStopping/no-conflict/RemoveStale=false", ownProbe)
		}

		// 通过 StartUSBMuxD 完整路径验证：返回可重试 errUSBMuxdStopping，绝不删 socket 也不进 manual_required。
		app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
		app.usbSocketPath = sock
		app.readMountInfo = func() ([]byte, error) { return nil, nil }
		app.mu.Lock()
		app.usbMuxChildPID = helperPID
		app.mu.Unlock()
		app.muxProcFactory = func(pctx context.Context, _ string, _ ...string) muxProcess {
			t.Fatal("must not spawn new usbmuxd while own child holds private pidfile lock")
			return &fakeMuxProc{ctx: pctx}
		}
		if err := app.StartUSBMuxD(); !errors.Is(err, errUSBMuxdStopping) {
			t.Fatalf("StartUSBMuxD() = %v, want errUSBMuxdStopping", err)
		}
		if _, statErr := os.Lstat(sock); statErr != nil {
			t.Fatalf("stale socket must not be deleted while own child is stopping: %v", statErr)
		}
	})

	t.Run("private pidfile dir prepared with strict non-sticky 0700 and rejects symlink/sticky/foreign owner", func(t *testing.T) {
		sock := shortTempSocketPath(t)
		euid := os.Geteuid()
		privateDir := filepath.Join(filepath.Dir(sock), fmt.Sprintf("iosbk-usb-%d", euid))

		app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
		app.usbSocketPath = sock
		app.readMountInfo = func() ([]byte, error) { return nil, nil }
		if _, err := app.prepareUSBMuxDWithProbe(ctx, sock, usbSocketProbeResult{}, nil); err != nil {
			t.Fatalf("prepareUSBMuxDWithProbe failed: %v", err)
		}
		info, err := os.Lstat(privateDir)
		if err != nil || info.Mode().Perm() != 0o700 || info.Mode()&os.ModeSticky != 0 {
			t.Fatalf("private pid dir mode = %v err=%v, want non-sticky 0700", info, err)
		}

		// sticky 目录拒绝
		if err := os.Chmod(privateDir, os.ModeSticky|0o700); err != nil {
			t.Fatal(err)
		}
		if probe := inspectUSBMuxdPrivatePIDDir(privateDir, euid); probe.Conflict != usbSocketConflictUnexpectedType {
			t.Fatalf("sticky private pid dir probe = %+v, want unexpected_file_type", probe)
		}
		if err := prepareUSBMuxPrivatePIDDir(privateDir, euid); err == nil {
			t.Fatal("prepareUSBMuxPrivatePIDDir must reject sticky directory")
		}

		// 异主目录拒绝
		if err := os.Chmod(privateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if probe := inspectUSBMuxdPrivatePIDDir(privateDir, euid+1); probe.Conflict != usbSocketConflictInspectFailed {
			t.Fatalf("foreign-owner private pid dir probe = %+v, want inspect_failed", probe)
		}

		// 符号链接目录拒绝
		if err := os.RemoveAll(privateDir); err != nil {
			t.Fatal(err)
		}
		target := t.TempDir()
		if err := os.Symlink(target, privateDir); err != nil {
			t.Fatal(err)
		}
		if probe := inspectUSBMuxdPrivatePIDDir(privateDir, euid); probe.Conflict != usbSocketConflictUnexpectedType {
			t.Fatalf("symlink private pid dir probe = %+v, want unexpected_file_type", probe)
		}
	})
}
