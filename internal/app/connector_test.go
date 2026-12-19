package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"iosbackup/internal/connector"
	"iosbackup/internal/i18n"
)

func newConnectorTestApplication(t *testing.T) *application {
	t.Helper()
	cfg := defaultRuntimeConfig()
	cfg.ConnectorEnabled = true
	app := newApplicationWithRuntime(t.Context(), cfg)
	// macOS 的 unix socket 路径上限 104 字节，长测试名下用短临时路径避免 bind invalid argument。
	sockDir, err := os.MkdirTemp("", "iosbk-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sockPath := filepath.Join(sockDir, "r")
	if len(sockPath) > 96 {
		_ = os.RemoveAll(sockDir)
		sockDir, err = os.MkdirTemp("/tmp", "iosbk-")
		if err != nil {
			t.Fatalf("MkdirTemp(/tmp): %v", err)
		}
		sockPath = filepath.Join(sockDir, "r")
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	app.remoteSocketPath = sockPath
	return app
}

func TestConnectorDefaultOnAndDisable(t *testing.T) {
	app := newApplication()
	if !app.remoteBridgeEnabled() {
		t.Fatal("default runtime config must enable remote USB connector")
	}
	if _, _, _, err := app.connector.CreateSession(time.Now()); err != nil {
		t.Fatalf("CreateSession with default enabled config: %v", err)
	}

	cfg := defaultRuntimeConfig()
	cfg.ConnectorEnabled = false
	off := newApplicationWithRuntime(t.Context(), cfg)
	if off.remoteBridgeEnabled() {
		t.Fatal("IOSBK_CONNECTOR_ENABLED=false must disable remote bridge")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/connector/session", nil)
	req.Header.Set("X-IOSBK-CSRF", off.csrfManager.Token())
	rec := httptest.NewRecorder()
	off.handleConnectorSessionCreate(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled session create status=%d, want 403", rec.Code)
	}
}

func TestConnectorDisabledHidesAddDeviceMenuItem(t *testing.T) {
	disabledHTML := renderIndex(t, homePayload{
		Locale:           "en",
		Timezone:         "Asia/Shanghai",
		Version:          "v1.5.7",
		ConnectorEnabled: false,
	})
	if strings.Contains(disabledHTML, `id="addDeviceMenuItem"`) {
		t.Fatal("addDeviceMenuItem must be hidden when ConnectorEnabled is false")
	}
	if strings.Contains(disabledHTML, `onclick="openConnectorModal()"`) {
		t.Fatal("connector trigger button must be hidden when ConnectorEnabled is false")
	}

	enabledHTML := renderIndex(t, homePayload{
		Locale:                   "en",
		Timezone:                 "Asia/Shanghai",
		Version:                  "v1.5.7",
		ConnectorEnabled:         true,
		ConnectorDownloadBaseURL: "https://mirror.example.com/connector",
	})
	if !strings.Contains(enabledHTML, `id="addDeviceMenuItem"`) {
		t.Fatal("addDeviceMenuItem must render when ConnectorEnabled is true")
	}
	if !strings.Contains(enabledHTML, `https://mirror.example.com/connector`) {
		t.Fatal("download base meta tag missing when configured")
	}
}

func TestConnectorTokenIndependentOfCSRFSecret(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = nil
	now := time.Now()
	sid, code, _, err := app.connector.CreateSession(now)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	gotSID, tok1, err := app.connector.ExchangeCode(code, now)
	if err != nil || gotSID != sid || len(tok1) < 32 {
		t.Fatalf("ExchangeCode without csrfManager failed: sid=%q len=%d err=%v", gotSID, len(tok1), err)
	}
	_, code2, _, _ := app.connector.CreateSession(now)
	_, tok2, err := app.connector.ExchangeCode(code2, now)
	if err != nil || tok1 == tok2 {
		t.Fatalf("expected distinct random opaque tokens, err=%v", err)
	}
}

func attachTestConnectorTunnel(t *testing.T, app *application) string {
	t.Helper()
	now := time.Now()
	sid, code, _, err := app.connector.CreateSession(now)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := app.connector.ExchangeCode(code, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.connector.ReserveTunnel(tok, now); err != nil {
		t.Fatal(err)
	}
	upgraded := make(chan *connector.WSConn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := connector.Upgrade(w, r)
		if err != nil {
			t.Errorf("test upgrade failed: %v", err)
			return
		}
		upgraded <- ws
	}))
	clientConn, _, err := wsTestDial("ws"+strings.TrimPrefix(srv.URL, "http"), "")
	if err != nil {
		srv.Close()
		t.Fatalf("test ws dial: %v", err)
	}
	serverWS := <-upgraded
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverWS.Close()
		srv.Close()
	})
	if err := app.connector.AttachTunnel(sid, serverWS, connector.NewBridge(app.remoteBridgeSocketPath())); err != nil {
		t.Fatal(err)
	}
	return sid
}

func TestRemoteBackendScanRequiresTunnelAndMergesIntoUSB(t *testing.T) {
	app := newConnectorTestApplication(t)
	var called atomic.Int32
	app.cmdRunner = func(_ context.Context, name string, args []string, env []string) ([]byte, error) {
		called.Add(1)
		joined := strings.Join(env, "\n")
		if !strings.Contains(joined, "USBMUXD_SOCKET_ADDRESS=UNIX:"+app.remoteBridgeSocketPath()) {
			return nil, fmt.Errorf("remote scan missing bridge socket in env: %s", joined)
		}
		if name == cmdIdeviceID && len(args) > 0 && args[len(args)-1] == "-n" {
			return nil, fmt.Errorf("remote USB scan must not pass -n: %v", args)
		}
		if name == cmdIdeviceID {
			return []byte("remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde (usb)\n"), nil
		}
		return []byte(""), nil
	}
	result := app.scanConnection(t.Context(), connectionRemote, false)
	if result.err == nil || len(result.devices) != 0 {
		t.Fatalf("scan without tunnel must fail fast, got err=%v devices=%v", result.err, result.devices)
	}

	sid := attachTestConnectorTunnel(t, app)
	t.Cleanup(func() {
		app.remotePairingMu.Lock()
		app.remotePairingMu.Unlock()
	})
	result = app.scanConnection(t.Context(), connectionRemote, false)
	if result.err != nil {
		t.Fatalf("scan with tunnel failed: %v", result.err)
	}
	d := result.devices["remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde"]
	if d == nil || !d.remoteConnection || d.Connection != connectTypeUSB {
		t.Fatalf("unexpected remote device: %+v", d)
	}
	rawJSON, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(rawJSON)), "remoteconnection") {
		t.Fatalf("device JSON must not serialize internal remoteConnection marker: %s", rawJSON)
	}
	if called.Load() == 0 {
		t.Fatal("cmdRunner was not invoked")
	}

	app.publishConnectionScan(connectionRemote, connectionScan{
		devices:    result.devices,
		sequence:   1,
		generation: 0,
	})
	app.mu.RLock()
	usb, _, _ := app.connectionListsUnsafe()
	app.mu.RUnlock()
	if _, ok := usb["remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde"]; !ok {
		t.Fatalf("remote device missing from USB list: %v", usb)
	}
	app.applyPresenceSnapshotValid(usb, nil, time.Now(), [3]bool{true, true, true}, 0)
	app.mu.RLock()
	pub := app.devices["remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde"]
	remoteFlag := pub != nil && pub.remoteConnection
	app.mu.RUnlock()
	if !remoteFlag {
		t.Fatalf("presence snapshot dropped remoteConnection marker: %+v", pub)
	}

	app.connector.DetachTunnel(sid, i18n.ConnectorDisconnected, "")
	app.remoteBridgeDisconnected()
	app.mu.RLock()
	usbAfter, _, _ := app.connectionListsUnsafe()
	app.mu.RUnlock()
	if len(usbAfter) != 0 {
		t.Fatalf("stale remote device remained in USB list after disconnect: %v", usbAfter)
	}
}

func TestBackupCommandEnvSelectsSocket(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "")
	envValue := func(env []string, key string) string {
		prefix := key + "="
		val := ""
		for _, entry := range env {
			if strings.HasPrefix(entry, prefix) {
				val = strings.TrimPrefix(entry, prefix)
			}
		}
		return val
	}

	app := newConnectorTestApplication(t)
	if got, want := envValue(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeUSB, remoteConnection: true}), "USBMUXD_SOCKET_ADDRESS"), "UNIX:"+app.remoteBridgeSocketPath(); got != want {
		t.Fatalf("remote device USBMUXD_SOCKET_ADDRESS = %q, want %q", got, want)
	}
	if got := envValue(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeUSB}), "USBMUXD_SOCKET_ADDRESS"); got != "" {
		t.Fatalf("local USB device should not override USBMUXD_SOCKET_ADDRESS, got %q", got)
	}
	if got := envValue(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeNetwork}), "USBMUXD_SOCKET_ADDRESS"); got != netmuxdAddr {
		t.Fatalf("Wi-Fi device USBMUXD_SOCKET_ADDRESS = %q, want %q", got, netmuxdAddr)
	}
}

func TestMuxRecoveryAccountsForRemoteConnection(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.mu.Lock()
	app.connectionServices[connectionRemote].generation = 7
	epoch := app.connectionEpochUnsafe(&device{UDID: "u", Connection: connectTypeUSB, remoteConnection: true})
	app.connectionFlights[connectionRemote] = &connectionFlight{done: make(chan struct{})}
	busy := app.connectionBusyUnsafe()
	app.connectionFlights[connectionRemote] = nil
	app.mu.Unlock()
	if epoch != 7 {
		t.Fatalf("connectionEpochUnsafe for remote device = %d, want 7", epoch)
	}
	if !busy {
		t.Fatal("connectionBusyUnsafe must account for in-flight connectionRemote scan")
	}
}

func TestHandleConnectorControlMessageSecurityAndPermissions(t *testing.T) {
	app := newConnectorTestApplication(t)
	dir := t.TempDir()
	app.lockdownDir = dir
	sid := attachTestConnectorTunnel(t, app)

	validPlist := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>HostID</key><string>HOST-1</string></dict></plist>`)
	b64 := base64.StdEncoding.EncodeToString(validPlist)

	t.Run("rejects_system_configuration", func(t *testing.T) {
		app.connector.BeginPairRecordRequest([]string{"SystemConfiguration"})
		sysMsg, _ := json.Marshal(map[string]string{"op": "pair-record", "udid": "SystemConfiguration", "plist": b64})
		app.handleConnectorControlMessage(sysMsg)
		if _, err := os.Stat(filepath.Join(dir, "SystemConfiguration.plist")); err == nil {
			t.Fatal("SystemConfiguration.plist must never be written via control channel")
		}
	})

	t.Run("rejects_unrequested_udid", func(t *testing.T) {
		unreqMsg, _ := json.Marshal(map[string]string{"op": "pair-record", "udid": "UNREQUESTED1111", "plist": b64})
		app.handleConnectorControlMessage(unreqMsg)
		if _, err := os.Stat(filepath.Join(dir, "UNREQUESTED1111.plist")); err == nil {
			t.Fatal("unrequested UDID must not be written")
		}
	})

	t.Run("installs_requested_udid_privately", func(t *testing.T) {
		const udid = "AAAA1111BBBB2222CCCC3333"
		if req, _ := app.connector.BeginPairRecordRequest([]string{udid}); len(req) != 1 {
			t.Fatalf("expected pair record request for %s, got %v", udid, req)
		}
		okMsg, _ := json.Marshal(map[string]string{"op": "pair-record", "udid": strings.ToLower(udid), "plist": b64})
		app.handleConnectorControlMessage(okMsg)
		target := filepath.Join(dir, udid+".plist")
		got, err := os.ReadFile(target)
		if err != nil || string(got) != string(validPlist) {
			t.Fatalf("expected pair record at %s: err=%v got=%q", target, err, got)
		}
		info, err := os.Stat(target)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected mode 0600, got %v %o", err, info.Mode().Perm())
		}
	})

	t.Run("preserves_existing_record", func(t *testing.T) {
		const existingUDID = "EEEE5555FFFF666677778888"
		existingPath := filepath.Join(dir, existingUDID+".plist")
		if err := os.WriteFile(existingPath, []byte("original-record"), 0o600); err != nil {
			t.Fatal(err)
		}
		if req, _ := app.connector.BeginPairRecordRequest([]string{existingUDID}); len(req) != 1 {
			t.Fatalf("expected pair record request for %s, got %v", existingUDID, req)
		}
		overwriteMsg, _ := json.Marshal(map[string]string{"op": "pair-record", "udid": existingUDID, "plist": b64})
		app.handleConnectorControlMessage(overwriteMsg)
		gotExisting, err := os.ReadFile(existingPath)
		if err != nil || string(gotExisting) != "original-record" {
			t.Fatalf("existing pair record was overwritten: %q %v", gotExisting, err)
		}
	})

	t.Run("surfaces_permission_warning_on_session", func(t *testing.T) {
		errMsg, _ := json.Marshal(map[string]any{
			"op":    "pair-record-error",
			"kind":  "permission",
			"udids": []string{"NEWUDID1"},
			"error": "sudo iosbk-connector connect --server <URL> --code <NEW_CODE>",
		})
		app.handleConnectorControlMessage(errMsg)
		view, ok := app.connector.GetSession(sid, time.Now())
		if !ok || view.WarningCode != i18n.ConnectorPairRecordPermission || !strings.Contains(view.WarningDetail, "sudo iosbk-connector connect") {
			t.Fatalf("permission warning not surfaced on session: %+v", view)
		}
	})
}

func TestPairingOnlyMarksConnectorPairedOnActualSuccess(t *testing.T) {
	setupApp := func(t *testing.T, allowValidate bool) (*application, string, *device, *atomic.Int32) {
		t.Helper()
		app := newConnectorTestApplication(t)
		now := time.Now()
		sid, code, _, _ := app.connector.CreateSession(now)
		_, tok, _ := app.connector.ExchangeCode(code, now)
		if _, err := app.connector.ReserveTunnel(tok, now); err != nil {
			t.Fatal(err)
		}
		if err := app.connector.AttachTunnel(sid, nil, connector.NewBridge(app.remoteBridgeSocketPath())); err != nil {
			t.Fatal(err)
		}
		const udid = "REMOTE-TRUST-TEST-001"
		dev := &device{UDID: udid, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
		app.mu.Lock()
		app.devices[udid] = dev
		app.mu.Unlock()
		var wifiSyncCalls atomic.Int32
		app.cmdRunner = func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
			if name == cmdIdevicePair {
				if allowValidate {
					return []byte("SUCCESS: Validated pairing"), nil
				}
				return []byte("ERROR: Please accept the trust dialog on the screen of device"), errors.New("exit 1")
			}
			if name == cmdIdeviceWiFiSync {
				wifiSyncCalls.Add(1)
				return []byte("EnableWifiConnections=true\n"), nil
			}
			return nil, nil
		}
		return app, sid, dev, &wifiSyncCalls
	}

	t.Run("waiting_for_trust_does_not_mark_paired", func(t *testing.T) {
		app, sid, dev, _ := setupApp(t, false)
		app.pairDeviceInTask(dev)
		view, _ := app.connector.GetSession(sid, time.Now())
		if view.State == connector.StatePaired {
			t.Fatal("connector session must not transition to paired while waiting for Trust")
		}
	})

	t.Run("retry_after_trust_marks_paired", func(t *testing.T) {
		app, sid, dev, wifiSyncCalls := setupApp(t, true)
		app.retryPairAfterTrustWithSchedule(dev.UDID, 1*time.Millisecond, 3)
		app.retryConnectorWiFiSync()
		view, _ := app.connector.GetSession(sid, time.Now())
		if view.State != connector.StatePaired || view.UDID != dev.UDID {
			t.Fatalf("expected paired session after trust retry, got %+v", view)
		}
		if got := wifiSyncCalls.Load(); got != 1 {
			t.Fatalf("idevice_wifi_sync calls = %d, want 1", got)
		}
	})
}

func TestScheduleRemotePairingRetriesUnknownStateOffline(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.cmdRunner = func(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
		if name == cmdIdevicePair {
			return []byte("ERROR: pairing failed"), errors.New("exit 1")
		}
		return []byte(""), nil
	}
	app.mu.Lock()
	app.devices["AAAA1111BBBB2222CCCC3333"] = &device{
		UDID: "AAAA1111BBBB2222CCCC3333", Connection: connectTypeUSB,
		IsOnline: true, remoteConnection: true,
	}
	app.deviceOperationStates["AAAA1111BBBB2222CCCC3333"] = deviceOperationState{PairingState: pairingStateUnknown}
	app.mu.Unlock()

	done := make(chan struct{}, 1)
	go func() {
		app.scheduleRemotePairing(false)
		app.remotePairingMu.Lock()
		app.remotePairingMu.Unlock()
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduleRemotePairing did not finish")
	}
	app.mu.RLock()
	state := app.deviceOperationStates["AAAA1111BBBB2222CCCC3333"].PairingState
	app.mu.RUnlock()
	if state == pairingStateUnknown || state == "" {
		t.Fatalf("pairing state remained unknown: %q", state)
	}
}

func TestBuildStatusSnapshotAndSessionStatusConcurrentRaceFree(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid, _, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = app.buildStatusSnapshot()
				req := httptest.NewRequest(http.MethodGet, "/api/connector/session/"+sid, nil)
				rec := httptest.NewRecorder()
				app.handleConnectorSessionStatus(rec, req)
				app.requestConnectorPairRecords()
			}
		}()
	}
	wg.Wait()
}

func TestRemotePresenceDecoupledFromLocalUSB(t *testing.T) {
	t.Run("no_usb_host_marks_remote_device_offline_on_unplug_and_disconnect", func(t *testing.T) {
		app := newConnectorTestApplication(t)
		app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }
		sid := attachTestConnectorTunnel(t, app)
		t.Cleanup(func() {
			app.remotePairingMu.Lock()
			app.remotePairingMu.Unlock()
		})

		const udid = "REMOTE-NOUSB-0001"
		// 本地 USB 后端不可用（无 USB 口 / usbmuxd 报错），valid[0] == false。
		app.publishConnectionScan(connectionUSB, connectionScan{
			err:        errors.New("usbmuxd unavailable"),
			code:       "connection_unavailable",
			sequence:   1,
			generation: 0,
			completed:  time.Now(),
		})
		app.publishConnectionScan(connectionRemote, connectionScan{
			devices: map[string]*device{
				udid: {UDID: udid, Connection: connectTypeUSB, remoteConnection: true},
			},
			sequence:   1,
			generation: 0,
			completed:  time.Now(),
		})
		app.mu.RLock()
		d := app.devices[udid]
		online1 := d != nil && d.IsOnline
		app.mu.RUnlock()
		if !online1 {
			t.Fatalf("expected remote device online on no-USB host, got %+v", d)
		}

		// 设备从远程电脑拔线：远程扫描成功且为空，即使本地 valid[0]==false 也必须立刻下线。
		app.publishConnectionScan(connectionRemote, connectionScan{
			devices:    map[string]*device{},
			sequence:   2,
			generation: 0,
			completed:  time.Now(),
		})
		app.mu.RLock()
		onlineAfterUnplug := app.devices[udid].IsOnline
		unknownAfterUnplug := app.devices[udid].PresenceUnknown
		app.mu.RUnlock()
		if onlineAfterUnplug || unknownAfterUnplug {
			t.Fatalf("remote device stayed online/unknown after unplug on no-USB host: online=%v unknown=%v", onlineAfterUnplug, unknownAfterUnplug)
		}

		// 重新插回后再断开隧道：同样必须立刻下线。
		app.publishConnectionScan(connectionRemote, connectionScan{
			devices: map[string]*device{
				udid: {UDID: udid, Connection: connectTypeUSB, remoteConnection: true},
			},
			sequence:   3,
			generation: 0,
			completed:  time.Now(),
		})
		app.connector.DetachTunnel(sid, i18n.ConnectorDisconnected, "")
		app.remoteBridgeDisconnected()
		app.mu.RLock()
		onlineAfterDisconnect := app.devices[udid].IsOnline
		unknownAfterDisconnect := app.devices[udid].PresenceUnknown
		app.mu.RUnlock()
		if onlineAfterDisconnect || unknownAfterDisconnect {
			t.Fatalf("remote device stayed online/unknown after tunnel disconnect on no-USB host: online=%v unknown=%v", onlineAfterDisconnect, unknownAfterDisconnect)
		}
	})

	t.Run("usb_healthy_host_does_not_drop_remote_device_on_remote_timeout", func(t *testing.T) {
		app := newConnectorTestApplication(t)
		app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }
		_ = attachTestConnectorTunnel(t, app)
		t.Cleanup(func() {
			app.remotePairingMu.Lock()
			app.remotePairingMu.Unlock()
		})

		const udid = "REMOTE-TIMEOUT-0001"
		app.publishConnectionScan(connectionUSB, connectionScan{
			devices:    map[string]*device{},
			sequence:   1,
			generation: 0,
			completed:  time.Now(),
		})
		app.publishConnectionScan(connectionRemote, connectionScan{
			devices: map[string]*device{
				udid: {UDID: udid, Connection: connectTypeUSB, remoteConnection: true},
			},
			sequence:   1,
			generation: 0,
			completed:  time.Now(),
		})
		// 远程扫描偶发超时：本地 USB 虽健康（valid[0]==true），远程设备应标记 PresenceUnknown 而非误判离线。
		app.publishConnectionScan(connectionRemote, connectionScan{
			err:        context.DeadlineExceeded,
			code:       "connection_timeout",
			sequence:   2,
			generation: 0,
			completed:  time.Now(),
		})
		app.mu.RLock()
		d := app.devices[udid]
		online := d != nil && d.IsOnline
		unknown := d != nil && d.PresenceUnknown
		app.mu.RUnlock()
		if !online || !unknown {
			t.Fatalf("remote device should remain online+unknown on remote scan timeout, got online=%v unknown=%v", online, unknown)
		}
	})
}

func TestRemotePairingFailureClosesTunnelAndPreservesError(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	const udid = "REMOTE-FAIL-CLOSE-1"
	dev := &device{UDID: udid, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.mu.Lock()
	app.devices[udid] = dev
	app.mu.Unlock()

	app.cmdRunner = func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
		if name == cmdIdevicePair {
			return []byte("ERROR: User denied the trust dialog"), errors.New("exit 1")
		}
		return nil, nil
	}

	app.pairDeviceInTask(dev)
	// 断连收尾后应保留精确的 api.trust_denied，并释放槽位以供用户点击“重试”建立新隧道。
	app.connector.DetachTunnel(sid, i18n.ConnectorDisconnected, "")
	view, ok := app.connector.GetSession(sid, time.Now())
	if !ok || view.State != connector.StateFailed || view.ErrorCode != i18n.TrustDenied {
		t.Fatalf("expected preserved api.trust_denied, got %+v", view)
	}
	_, code2, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatalf("CreateSession retry: %v", err)
	}
	_, tok2, err := app.connector.ExchangeCode(code2, time.Now())
	if err != nil {
		t.Fatalf("ExchangeCode retry: %v", err)
	}
	if _, err := app.connector.ReserveTunnel(tok2, time.Now()); err != nil {
		t.Fatalf("retry tunnel should not hit 409 busy: %v", err)
	}
}

func TestRemoteTrustTimeoutSurfacesToSession(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	const udid = "REMOTE-TRUST-TIMEOUT-1"
	dev := &device{UDID: udid, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.mu.Lock()
	app.devices[udid] = dev
	app.mu.Unlock()

	app.cmdRunner = func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
		if name == cmdIdevicePair {
			return []byte("ERROR: Please accept the trust dialog on the screen of device"), errors.New("exit 1")
		}
		return nil, nil
	}
	app.retryPairAfterTrustWithSchedule(udid, 1*time.Millisecond, 2)
	view, ok := app.connector.GetSession(sid, time.Now())
	if !ok || view.State != connector.StateFailed || view.ErrorCode != i18n.PairTimeout {
		t.Fatalf("expected pair_timeout on connector session, got %+v", view)
	}
}

func TestSecondRemoteDeviceAndFailedWiFiSyncRetry(t *testing.T) {
	app := newConnectorTestApplication(t)
	_ = attachTestConnectorTunnel(t, app)
	d1 := &device{UDID: "REMOTE-MULTI-1", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	d2 := &device{UDID: "REMOTE-MULTI-2", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.mu.Lock()
	app.devices[d1.UDID] = d1
	app.devices[d2.UDID] = d2
	app.mu.Unlock()

	var d2FailOnce atomic.Bool
	d2FailOnce.Store(true)
	var mu sync.Mutex
	wifiSyncSuccess := map[string]int{}
	app.cmdRunner = func(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
		if name == cmdIdevicePair {
			return []byte("SUCCESS: Validated pairing"), nil
		}
		if name == cmdIdeviceWiFiSync {
			udid := ""
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-u" {
					udid = args[i+1]
				}
			}
			if udid == d2.UDID && d2FailOnce.Swap(false) {
				return []byte("ERROR: device locked"), errors.New("exit 1")
			}
			mu.Lock()
			wifiSyncSuccess[udid]++
			mu.Unlock()
			return []byte("EnableWifiConnections=true\n"), nil
		}
		return nil, nil
	}

	app.pairDeviceInTask(d1)
	app.pairDeviceInTask(d2) // 第二台设备：首次 wifi_sync 模拟临时失败，应允许重试。
	app.retryConnectorWiFiSync()

	mu.Lock()
	c1, c2 := wifiSyncSuccess[d1.UDID], wifiSyncSuccess[d2.UDID]
	mu.Unlock()
	if c1 != 1 || c2 != 1 {
		t.Fatalf("wifi_sync successes got d1=%d d2=%d, want 1 and 1", c1, c2)
	}
}

func TestScheduleRemotePairingForceRepairsPreviouslyFailedOrPairedDevice(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	const udid = "REMOTE-RECONNECT-0001"
	app.mu.Lock()
	app.devices[udid] = &device{
		UDID: udid, Connection: connectTypeUSB,
		IsOnline: true, remoteConnection: true,
	}
	// 模拟该设备此前断连留下了 failed 状态；新隧道重连后 force=true 必须重新校验并推动会话进入 paired。
	app.deviceOperationStates[udid] = deviceOperationState{PairingState: pairingStateFailed, PairingErrorCode: "device_unavailable"}
	app.mu.Unlock()

	app.cmdRunner = func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
		if name == cmdIdevicePair {
			return []byte("SUCCESS: Validated pairing"), nil
		}
		if name == cmdIdeviceWiFiSync {
			return []byte("EnableWifiConnections=true\n"), nil
		}
		return nil, nil
	}

	app.scheduleRemotePairing(true)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view, ok := app.connector.GetSession(sid, time.Now())
		if ok && view.State == connector.StatePaired && view.UDID == udid {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	view, _ := app.connector.GetSession(sid, time.Now())
	t.Fatalf("reconnected device did not transition connector session to paired: %+v", view)
}

func TestCompleteConnectorPairingDoesNotLoopRefresh(t *testing.T) {
	app := newConnectorTestApplication(t)
	_ = attachTestConnectorTunnel(t, app)
	const udid = "REMOTE-LOOP-0001"
	app.lockdownDir = t.TempDir()
	// 预先放一份配对记录，避免 pair-record 安装触发额外刷新。
	if err := os.WriteFile(filepath.Join(app.lockdownDir, udid+".plist"), []byte("<?xml version=\"1.0\"?><plist version=\"1.0\"><dict><key>HostID</key><string>H</string></dict></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteSocketEnv := "USBMUXD_SOCKET_ADDRESS=UNIX:" + app.remoteBridgeSocketPath()
	app.cmdRunner = func(_ context.Context, name string, _ []string, env []string) ([]byte, error) {
		switch name {
		case cmdIdeviceID:
			// A locally enumerated copy would take precedence over the remote device.
			if slices.Contains(env, remoteSocketEnv) {
				return []byte(udid + " (USB)\n"), nil
			}
			return nil, nil
		case cmdIdevicePair:
			return []byte("SUCCESS: Validated pairing"), nil
		case cmdIdeviceWiFiSync:
			return []byte("EnableWifiConnections=true\n"), nil
		case cmdIdeviceInfo:
			return []byte("DeviceName: TestPhone\n"), nil
		}
		return nil, nil
	}

	waitForRemotePairing := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			app.remotePairingMu.Lock()
			app.remotePairingMu.Unlock()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("background remote pairing did not finish")
		}
	}
	refreshState := func() (bool, uint64) {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.connectionRefreshPending, app.connectionRefreshRevision
	}

	app.requestConnectionRefresh()
	app.refreshRecoveredConnections()
	// Enumerating a remote device can schedule background pairing. The scheduler
	// takes remotePairingMu before starting the worker, which releases it only
	// after pairing and Wi-Fi sync have had a chance to request another refresh.
	waitForRemotePairing()
	pending, revision := refreshState()
	if !pending || revision <= 1 {
		t.Fatalf("initial pairing did not request a follow-up refresh: pending=%v revision=%d", pending, revision)
	}

	for round := 2; round <= 3; round++ {
		app.refreshRecoveredConnections()
		waitForRemotePairing()
		if pending, got := refreshState(); pending || got != revision {
			t.Fatalf("recovery refresh %d re-armed or left pending work: pending=%v revision=%d->%d", round, pending, revision, got)
		}
	}
}

func TestRequestConnectorPairRecordsRequiresPairedDevice(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.lockdownDir = t.TempDir()
	_ = attachTestConnectorTunnel(t, app)

	const unpairedUDID = "REMOTE-UNPAIRED-0001"
	const pairedUDID = "REMOTE-PAIRED-0002"
	app.mu.Lock()
	app.devices[unpairedUDID] = &device{UDID: unpairedUDID, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.devices[pairedUDID] = &device{UDID: pairedUDID, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.deviceOperationStates[unpairedUDID] = deviceOperationState{PairingState: pairingStateWaitingForTrust}
	app.deviceOperationStates[pairedUDID] = deviceOperationState{PairingState: pairingStatePaired}
	app.mu.Unlock()

	app.requestConnectorPairRecords()

	if _, ok := app.connector.MatchRequestedPairRecord(unpairedUDID); ok {
		t.Fatal("unpaired remote device must not trigger pair-record request before pairing succeeds")
	}
	if canonical, ok := app.connector.MatchRequestedPairRecord(pairedUDID); !ok || canonical != pairedUDID {
		t.Fatalf("expected paired remote device to be requested, got canonical=%q ok=%v", canonical, ok)
	}
}

func TestHandleConnectorPairRecordWriteFailureAllowsRetryAndWarns(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	const udid = "REMOTE-SAVEFAIL-0001"
	// 将 lockdownDir 指向普通文件而非目录，制造可复现的 CreatePrivateFile 写入失败。
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	app.lockdownDir = blocker

	toReq, _ := app.connector.BeginPairRecordRequest([]string{udid})
	if len(toReq) != 1 {
		t.Fatalf("expected 1 requested udid, got %v", toReq)
	}
	validPlist := []byte("<?xml version=\"1.0\"?><plist version=\"1.0\"><dict><key>HostID</key><string>ABC</string></dict></plist>")
	msg, _ := json.Marshal(map[string]any{
		"op":    "pair-record",
		"udid":  udid,
		"plist": base64.StdEncoding.EncodeToString(validPlist),
	})
	app.handleConnectorControlMessage(msg)

	view, ok := app.connector.GetSession(sid, time.Now())
	if !ok || view.WarningCode != i18n.ConnectorPairRecordSaveFailed || view.WarningDetail == "" {
		t.Fatalf("expected save failure warning on session, got %+v", view)
	}
	// 必须已恢复可重试状态，不能永久卡在 PairRecordPending。
	retryList, _ := app.connector.BeginPairRecordRequest([]string{udid})
	if len(retryList) != 1 || retryList[0] != udid {
		t.Fatalf("expected udid retryable after write failure, got %v", retryList)
	}

	// 修复目录后重试落盘成功，并自动清除保存失败告警。
	goodDir := t.TempDir()
	app.lockdownDir = goodDir
	app.handleConnectorControlMessage(msg)

	if _, err := os.Stat(filepath.Join(goodDir, udid+".plist")); err != nil {
		t.Fatalf("expected pair record installed on retry: %v", err)
	}
	view, _ = app.connector.GetSession(sid, time.Now())
	if view.WarningCode != "" {
		t.Fatalf("expected save failure warning cleared after retry success, got %+v", view)
	}
}

func TestConnectorExchangeRateLimited(t *testing.T) {
	app := newConnectorTestApplication(t)
	handler := app.setupRoutes()
	for i := 0; i < hookFailLimit; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/connector/exchange", strings.NewReader(`{"code":"INVALID1"}`))
		req.RemoteAddr = "192.0.2.50:12345"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("attempt %d: status=%d, want 404", i+1, w.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/connector/exchange", strings.NewReader(`{"code":"INVALID1"}`))
	req.RemoteAddr = "192.0.2.50:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got status=%d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
}

func TestRemoteConnectionRoutingAndLocalUSBMuxdRestartIsolation(t *testing.T) {
	app := newConnectorTestApplication(t)
	const udid = "REMOTE-ROUTE-0001"
	remoteDev := &device{UDID: udid, Connection: connectTypeUSB, IsOnline: true, remoteConnection: true}
	app.mu.Lock()
	app.devices[udid] = remoteDev
	app.mu.Unlock()

	// 1) 本地 usbmuxd 重启不得把健康的远程 USB 设备标为 PresenceUnknown。
	app.connectionProcessStarted(connectionUSB)
	app.mu.RLock()
	unknown := app.devices[udid].PresenceUnknown
	app.mu.RUnlock()
	if unknown {
		t.Fatal("local usbmuxd restart must not mark remote USB device PresenceUnknown")
	}

	// 2) 即使意外出现 Connection=network + remoteConnection=true，ideviceCommand 也不得同时传 -n 与远端 socket。
	hybrid := &device{UDID: udid, Connection: connectTypeNetwork, IsOnline: true, remoteConnection: true}
	_, cancel, args, env := app.ideviceCommand(context.Background(), cmdKindShort, hybrid, nil, cmdIdeviceInfo, nil)
	cancel()
	for _, a := range args {
		if a == "-n" {
			t.Fatalf("remoteConnection device must not receive -n flag: %v", args)
		}
	}
	foundRemote := false
	for _, e := range env {
		if strings.HasPrefix(e, "USBMUXD_SOCKET_ADDRESS=UNIX:") {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("expected remote USBMUXD_SOCKET_ADDRESS in env: %v", env)
	}
}

func TestWiFiOnlineDeviceSwitchingToRemoteUSBTriggersPairing(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	const udid = "WIFI-TO-REMOTE-0001"

	// 设备此前已通过 Wi-Fi 在线且已完成配对。
	app.mu.Lock()
	app.devices[udid] = &device{UDID: udid, Connection: connectTypeNetwork, IsOnline: true, remoteConnection: false}
	app.deviceOperationStates[udid] = deviceOperationState{PairingState: pairingStatePaired}
	app.mu.Unlock()

	var pairCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
		switch name {
		case cmdIdevicePair:
			pairCalls.Add(1)
			return []byte("SUCCESS: Validated pairing"), nil
		case cmdIdeviceWiFiSync:
			return []byte("EnableWifiConnections=true\n"), nil
		default:
			return nil, nil
		}
	}

	// 切换到远程 USB 后，即便原本已在线且 PairingState=paired，仍必须触发远程配对并推进会话到 paired。
	app.mu.Lock()
	app.devices[udid].Connection = connectTypeUSB
	app.devices[udid].remoteConnection = true
	app.mu.Unlock()

	app.scheduleRemotePairing(false)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view, _ := app.connector.GetSession(sid, time.Now())
		if view.State == connector.StatePaired && pairCalls.Load() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	view, _ := app.connector.GetSession(sid, time.Now())
	t.Fatalf("expected remote pairing to run and mark session paired, state=%s pairCalls=%d", view.State, pairCalls.Load())
}

func TestConnectorDisconnectRequiresMatchingSessionID(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)

	// 过期 session_id 不得断开当前活跃隧道。
	if _, ok := app.connector.DisconnectActiveTunnel("stale-session-id"); ok {
		t.Fatal("stale session_id must not disconnect active tunnel")
	}
	// 空 session_id 或匹配 session_id 才允许返回目标隧道（当前测试 attach 的 ws=nil 故返回 false；用 Manager 确认匹配语义）。
	if active := app.connector.ActiveTunnel(); active == nil || active.SessionID != sid {
		t.Fatalf("expected active tunnel %q to remain intact, got %+v", sid, active)
	}
}

func TestConnectorRemainsUsableWhenLocalUSBSocketOccupied(t *testing.T) {
	app := newConnectorTestApplication(t)
	sid := attachTestConnectorTunnel(t, app)
	t.Cleanup(func() {
		app.remotePairingMu.Lock()
		app.remotePairingMu.Unlock()
	})

	// 本地 USB 进入 socket_occupied 降级。
	app.markUSBMuxConflict("/var/run/usbmuxd", usbSocketProbeResult{
		Conflict: usbSocketConflictMountPoint,
		Detail:   "exact bind mount",
	})

	const udid = "REMOTE-OCCUPIED-0001"
	var remoteCmdCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, name string, _ []string, env []string) ([]byte, error) {
		if envGet(env, "USBMUXD_SOCKET_ADDRESS") != "UNIX:"+app.remoteBridgeSocketPath() {
			return nil, fmt.Errorf("expected remote socket env, got %v", env)
		}
		remoteCmdCalls.Add(1)
		switch name {
		case cmdIdeviceID:
			return []byte(udid + " (usb)\n"), nil
		case cmdIdevicePair:
			return []byte("SUCCESS: Validated pairing"), nil
		case cmdIdeviceWiFiSync:
			return []byte("EnableWifiConnections=true\n"), nil
		default:
			return []byte("Remote Phone"), nil
		}
	}

	res := app.scanConnection(t.Context(), connectionRemote, false)
	if res.err != nil || res.devices[udid] == nil {
		t.Fatalf("remote scan must succeed while local USB is socket_occupied: %+v", res)
	}
	waitFor(t, func() bool {
		view, ok := app.connector.GetSession(sid, time.Now())
		return ok && view.State == connector.StatePaired
	}, 2*time.Second)

	if remoteCmdCalls.Load() == 0 {
		t.Fatal("expected remote commands to execute while local USB is degraded")
	}
	if _, err := app.runIdeviceCmd(t.Context(), cmdKindShort, &device{UDID: "LOCAL-1", Connection: connectTypeUSB}, cmdIdeviceInfo, "-k", "DeviceName"); !errors.Is(err, errUSBMuxSocketOccupied) {
		t.Fatalf("local USB command must stay blocked during socket_occupied, got %v", err)
	}
}
