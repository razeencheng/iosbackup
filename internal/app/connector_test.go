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
	app.remoteSocketPath = filepath.Join(t.TempDir(), "usbmuxd-remote")
	return app
}

func TestConnectorDefaultOffAndEnable(t *testing.T) {
	app := newApplication()
	if app.remoteBridgeEnabled() {
		t.Fatal("default runtime config must keep remote USB connector disabled")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/connector/session", nil)
	req.Header.Set("X-IOSBK-CSRF", app.csrfManager.Token())
	rec := httptest.NewRecorder()
	app.handleConnectorSessionCreate(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled session create status=%d, want 403", rec.Code)
	}

	on := newConnectorTestApplication(t)
	if !on.remoteBridgeEnabled() {
		t.Fatal("IOSBK_CONNECTOR_ENABLED=true must enable remote bridge")
	}
	if _, _, _, err := on.connector.CreateSession(time.Now()); err != nil {
		t.Fatalf("CreateSession when enabled: %v", err)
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

func TestConnectorTokenKeyFailsClosedWithoutCSRF(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = nil
	if _, err := app.connectorTokenKey(); err == nil {
		t.Fatal("nil csrfManager must fail closed instead of returning zero key")
	}
	if _, err := app.signConnectorToken("s1", time.Now()); err == nil {
		t.Fatal("signConnectorToken must fail when token key is unavailable")
	}
	if _, ok := app.verifyConnectorToken("a.b", time.Now()); ok {
		t.Fatal("verifyConnectorToken must fail when token key is unavailable")
	}
}

func TestConnectorTokenKeyDerivedAndStable(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()
	key1, err := app.connectorTokenKey()
	if err != nil {
		t.Fatal(err)
	}
	key2, err := app.connectorTokenKey()
	if err != nil {
		t.Fatal(err)
	}
	if string(key1) != string(key2) {
		t.Fatal("derived token key must be deterministic for same CSRF secret")
	}
	other := newConnectorTestApplication(t)
	other.csrfManager = newEphemeralCSRFManager()
	key3, err := other.connectorTokenKey()
	if err != nil {
		t.Fatal(err)
	}
	if string(key1) == string(key3) {
		t.Fatal("distinct CSRF secrets must derive distinct token keys")
	}
}

func attachTestConnectorTunnel(t *testing.T, app *application) string {
	t.Helper()
	now := time.Now()
	sid, code, _, err := app.connector.CreateSession(now)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := app.connector.ExchangeCode(code, now, app.signConnectorToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.connector.ReserveTunnel(sid, tok, now); err != nil {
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
	app.applyPresenceSnapshotValid(usb, nil, time.Now(), [2]bool{true, true}, 0)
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
		_, tok, _ := app.connector.ExchangeCode(code, now, app.signConnectorToken)
		if err := app.connector.ReserveTunnel(sid, tok, now); err != nil {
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
		app.scheduleRemotePairing()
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
