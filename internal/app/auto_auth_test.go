package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"iosbackup/internal/autoauth"
	"iosbackup/internal/netguard"
	notificationpkg "iosbackup/internal/notification"
	"iosbackup/internal/persistence"
	"iosbackup/internal/webhooksig"
)

const (
	testAutoAuthShareB = "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8="
	testAutoAuthHMAC   = "whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8="
)

type mockAutoAuthReceiver struct {
	server *httptest.Server
	spki   string
	hmac   []byte

	mu               sync.Mutex
	paths            []string
	unlockCount      atomic.Int32
	confirmCount     atomic.Int32
	abortCount       atomic.Int32
	lastConfirmTrig  string
	lastAbortReason  string
	sawShareNonUnlk  atomic.Bool
	unlockStatusCode int
	fuseCount        int
	fuseLocked       bool
	bleEncrypted     bool
	unlockNotifyCh   chan struct{}
	confirmNotifyCh  chan struct{}
}

func newMockAutoAuthReceiver(t *testing.T) *mockAutoAuthReceiver {
	t.Helper()
	hmacKey, err := webhooksig.ParseSecret(testAutoAuthHMAC)
	if err != nil {
		t.Fatal(err)
	}
	r := &mockAutoAuthReceiver{
		hmac:             hmacKey,
		unlockStatusCode: http.StatusOK,
		bleEncrypted:     true,
		unlockNotifyCh:   make(chan struct{}, 8),
		confirmNotifyCh:  make(chan struct{}, 8),
	}
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		id := req.Header.Get(webhooksig.HeaderWebhookID)
		ts := req.Header.Get(webhooksig.HeaderWebhookTS)
		sig := req.Header.Get(webhooksig.HeaderWebhookSig)
		var tsInt int64
		if err := json.Unmarshal([]byte(ts), &tsInt); err != nil {
			http.Error(w, "bad ts", http.StatusUnauthorized)
			return
		}
		if err := webhooksig.Verify(id, tsInt, body, sig, r.hmac); err != nil {
			http.Error(w, "bad sig", http.StatusUnauthorized)
			return
		}
		if req.URL.Path != "/v1/auth/unlock" && req.Header.Get(autoauth.HeaderAuthShare) != "" {
			r.sawShareNonUnlk.Store(true)
		}

		r.mu.Lock()
		r.paths = append(r.paths, req.URL.Path)
		statusCode := r.unlockStatusCode
		fuseCount := r.fuseCount
		fuseLocked := r.fuseLocked
		bleEncrypted := r.bleEncrypted
		r.mu.Unlock()

		switch req.URL.Path {
		case "/v1/status":
			_ = json.NewEncoder(w).Encode(autoauth.StatusResponse{
				ProtocolVersion:  1,
				Receiver:         "esp32c3-ble-hid",
				FirmwareVersion:  "1.0.0",
				ReplayMode:       autoauth.ReplayModeChallenge,
				BLEBonded:        true,
				BLEConnected:     true,
				BLEEncrypted:     bleEncrypted,
				NVSHMACEncrypted: true,
				Devices: []autoauth.StatusDevice{{
					DeviceIDHash: autoauth.DeviceIDHash("CONTROL"),
					KeyID:        "k1",
					FuseCount:    fuseCount,
					FuseMax:      2,
					FuseLocked:   fuseLocked,
				}},
			})
		case "/v1/auth/challenge":
			_ = json.NewEncoder(w).Encode(autoauth.ChallengeResponse{
				Challenge:    "8PHy8/T19vf4+fr7/P3+/w==",
				ExpiresInSec: 15,
			})
		case "/v1/auth/unlock":
			r.unlockCount.Add(1)
			select {
			case r.unlockNotifyCh <- struct{}{}:
			default:
			}
			if statusCode != http.StatusOK {
				w.WriteHeader(statusCode)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":       "fuse_locked",
					"fuse_count":  2,
					"fuse_max":    2,
					"fuse_locked": true,
				})
				return
			}
			r.mu.Lock()
			r.fuseCount++
			if r.fuseCount >= 2 {
				r.fuseLocked = true
			}
			fc := r.fuseCount
			r.mu.Unlock()
			_ = json.NewEncoder(w).Encode(autoauth.UnlockResponse{
				Status:    "accepted",
				FuseCount: fc,
				FuseMax:   2,
			})
		case "/v1/auth/confirmed":
			var reqBody autoauth.ConfirmedRequest
			_ = json.Unmarshal(body, &reqBody)
			r.mu.Lock()
			r.fuseCount = 0
			r.fuseLocked = false
			r.lastConfirmTrig = reqBody.Trigger
			r.mu.Unlock()
			r.confirmCount.Add(1)
			select {
			case r.confirmNotifyCh <- struct{}{}:
			default:
			}
			_ = json.NewEncoder(w).Encode(autoauth.ConfirmedResponse{Status: "ok", FuseCount: 0, FuseLocked: false})
		case "/v1/auth/aborted":
			var reqBody autoauth.AbortedRequest
			_ = json.Unmarshal(body, &reqBody)
			r.abortCount.Add(1)
			r.mu.Lock()
			r.lastAbortReason = reqBody.Reason
			fc, fl := r.fuseCount, r.fuseLocked
			r.mu.Unlock()
			_ = json.NewEncoder(w).Encode(autoauth.AbortedResponse{Status: "recorded", FuseCount: fc, FuseLocked: fl})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.server.Close)
	sum := sha256.Sum256(r.server.Certificate().RawSubjectPublicKeyInfo)
	r.spki = netguard.FormatSPKIPin(sum)
	return r
}

func (r *mockAutoAuthReceiver) endpoint() string {
	u, _ := url.Parse(r.server.URL)
	return "https://192.168.50.42:" + u.Port()
}

func (r *mockAutoAuthReceiver) dialToTestServer(ctx context.Context, network, _ string) (net.Conn, error) {
	u, _ := url.Parse(r.server.URL)
	var d net.Dialer
	return d.DialContext(ctx, network, u.Host)
}

func newAutoAuthTestApp(t *testing.T, recv *mockAutoAuthReceiver) *application {
	t.Helper()
	app := newHookTestApp(t)
	cfgPath := filepath.Join(t.TempDir(), "auto_auth_configs.json")
	allow := []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}
	mgr := newAutoAuthManager(cfgPath, app.secretStore, allow, nil)
	if recv != nil {
		mgr.clientFactory = func(cc autoauth.ClientConfig) (*autoauth.Client, error) {
			cc.DialContext = recv.dialToTestServer
			return autoauth.NewClient(cc)
		}
	}
	app.autoAuth = mgr
	app.paths.AutoAuthConfigFile = cfgPath
	return app
}

func sampleBundle(udid string, recv *mockAutoAuthReceiver) autoauth.PairingBundle {
	return autoauth.PairingBundle{
		SchemaVersion: 1,
		Receiver:      "esp32c3-ble-hid",
		Endpoint:      recv.endpoint(),
		TLSMode:       autoauth.TLSModePinnedSPKI,
		SPKISHA256:    recv.spki,
		ReplayMode:    autoauth.ReplayModeChallenge,
		DeviceIDHash:  autoauth.DeviceIDHash(udid),
		KeyID:         "k1",
		PasscodeMode:  autoauth.PasscodeModeNumeric6,
		ShareB:        testAutoAuthShareB,
		HMACSecret:    testAutoAuthHMAC,
	}
}

func authedAutoAuthReq(app *application, method, target string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.SetBasicAuth("iosbackup", "hook-test")
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-IOSBK-CSRF", app.csrfManager.Token())
	}
	rr := httptest.NewRecorder()
	app.setupRoutes().ServeHTTP(rr, req)
	return rr
}

func TestAutoAuthRoutesSecurityImportProbePatchAndRevoke(t *testing.T) {
	recv := newMockAutoAuthReceiver(t)
	app := newAutoAuthTestApp(t, recv)
	handler := app.setupRoutes()

	// 1. Unauthenticated request rejected with 401.
	rr := hookRequest(handler, http.MethodGet, "/api/auto-auth/state")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/auto-auth/state = %d, want 401", rr.Code)
	}

	// 2. Reject forbidden secret keys (top-level & nested).
	for _, raw := range []string{
		`{"risk_acknowledged":true,"bundle":{"schema_version":1,"passcode":"246810"}}`,
		`{"risk_acknowledged":true,"bundle":{"schema_version":1,"nested":{"share_a":"abc"}}}`,
	} {
		rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", []byte(raw))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("forbidden secret payload returned %d, want 400: %s", rr.Code, rr.Body.String())
		}
		if got := hookPayload(t, rr)["code"]; got != "api.auto_auth_forbidden_secret" {
			t.Fatalf("forbidden secret code = %v, want api.auto_auth_forbidden_secret", got)
		}
	}

	// 3. Reject missing risk acknowledgement and device mismatch.
	bundle := sampleBundle("CONTROL", recv)
	noAck, _ := json.Marshal(autoAuthImportRequest{Bundle: bundle, RiskAcknowledged: false})
	rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", noAck)
	if rr.Code != http.StatusBadRequest || hookPayload(t, rr)["code"] != "api.auto_auth_risk_ack_required" {
		t.Fatalf("missing risk ack: %d %s", rr.Code, rr.Body.String())
	}

	mismatchBundle := bundle
	mismatchBundle.DeviceIDHash = autoauth.DeviceIDHash("OTHER-DEVICE")
	mismatchRaw, _ := json.Marshal(autoAuthImportRequest{Bundle: mismatchBundle, RiskAcknowledged: true})
	rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", mismatchRaw)
	if rr.Code != http.StatusBadRequest || hookPayload(t, rr)["code"] != "api.auto_auth_device_mismatch" {
		t.Fatalf("device mismatch: %d %s", rr.Code, rr.Body.String())
	}

	// 4. Valid import succeeds with 0600 file and zero secret material in state or disk JSON.
	zeroDelay := 0
	validRaw, _ := json.Marshal(autoAuthImportRequest{
		Bundle:            bundle,
		RiskAcknowledged:  true,
		PreUnlockDelaySec: &zeroDelay,
	})
	rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", validRaw)
	if rr.Code != http.StatusOK {
		t.Fatalf("valid import = %d: %s", rr.Code, rr.Body.String())
	}
	info, err := os.Stat(app.paths.AutoAuthConfigFile)
	if err != nil {
		t.Fatalf("stat auto_auth_configs.json: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("auto_auth_configs.json mode = %o, want 0600", mode)
	}
	diskRaw, _ := os.ReadFile(app.paths.AutoAuthConfigFile)
	for _, secret := range []string{testAutoAuthShareB, testAutoAuthHMAC} {
		if strings.Contains(string(diskRaw), secret) {
			t.Fatalf("disk config leaked secret %q", secret)
		}
	}

	// 5. GET /api/auto-auth/state exposes zero secret material.
	rr = authedAutoAuthReq(app, http.MethodGet, "/api/auto-auth/state", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET state = %d: %s", rr.Code, rr.Body.String())
	}
	stateBody := rr.Body.String()
	for _, secret := range []string{testAutoAuthShareB, testAutoAuthHMAC} {
		if strings.Contains(stateBody, secret) {
			t.Fatalf("state API leaked secret %q", secret)
		}
	}

	// 6. POST .../probe calls ONLY GET /v1/status, never sends X-IOSBK-Auth-Share, never triggers unlock.
	rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/probe", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST probe = %d: %s", rr.Code, rr.Body.String())
	}
	if recv.unlockCount.Load() != 0 {
		t.Fatalf("probe triggered unlock %d times, want 0", recv.unlockCount.Load())
	}
	if recv.sawShareNonUnlk.Load() {
		t.Fatal("probe unexpectedly sent X-IOSBK-Auth-Share header")
	}

	// 7. PATCH updates allowed_sources and pre_unlock_delay_sec.
	patchRaw := []byte(`{"enabled":false,"allowed_sources":["automatic","manual"],"pre_unlock_delay_sec":10}`)
	rr = authedAutoAuthReq(app, http.MethodPatch, "/api/auto-auth/devices/CONTROL", patchRaw)
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH = %d: %s", rr.Code, rr.Body.String())
	}

	// 8. DELETE works even after the device was removed from active devices map, and wipes secrets.enc first.
	app.autoAuth.mu.RLock()
	bindingID := app.autoAuth.configs["CONTROL"].BindingID
	app.autoAuth.mu.RUnlock()
	app.mu.Lock()
	delete(app.devices, "CONTROL")
	app.mu.Unlock()
	rr = authedAutoAuthReq(app, http.MethodDelete, "/api/auto-auth/devices/CONTROL", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE on removed device = %d: %s", rr.Code, rr.Body.String())
	}
	shareKey, hmacKey, _ := autoAuthSecretKeys("CONTROL", bindingID)
	for _, k := range []string{shareKey, hmacKey} {
		if _, err := app.secretStore.GetSecret(k); err != persistence.ErrSecretNotFound {
			t.Fatalf("secret %s not deleted on revoke: err=%v", k, err)
		}
	}
}

func TestAutoAuthWatchdogRT01WaitingDevice208NeverConfirmsAndAppliesCooldown(t *testing.T) {
	recv := newMockAutoAuthReceiver(t)
	app := newAutoAuthTestApp(t, recv)
	app.paths.BackupBase = t.TempDir()
	app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

	capture := &captureWaitingAuthNotifier{ch: make(chan notificationpkg.Message, 4)}
	notifMgr := newNotificationManager()
	defer notifMgr.Close()
	if err := notifMgr.AddNotifier(capture); err != nil {
		t.Fatal(err)
	}
	notifMgr.SetRules(map[string][]string{string(notificationSystemError): {capture.GetName()}})
	app.replaceNotificationManager(notifMgr)

	delay := 0
	if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
		Bundle:            sampleBundle("CONTROL", recv),
		RiskAcknowledged:  true,
		PreUnlockDelaySec: &delay,
	}); err != nil {
		t.Fatalf("importBundle: %v", err)
	}

	// Simulate automatic backup job hitting waiting_authorization -> waiting_device -> ErrorCode 208 (device locked).
	job := &backupJob{id: "job-rt01", udid: "CONTROL", source: autoauth.SourceAutomatic}
	app.mu.Lock()
	app.backupJobs["CONTROL"] = job
	app.mu.Unlock()

	script := filepath.Join(t.TempDir(), "rt01-208.sh")
	body := "#!/bin/sh\n" +
		"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
		"sleep 0.2\n" +
		"printf 'IOSBK_ACTIVITY 1 waiting_device\\n' >&2\n" +
		"printf 'ErrorCode 208: Device locked\\n' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
		return newExecCmd(ctx, script)
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	dev := &device{UDID: "CONTROL", Name: "Night iPhone", Connection: connectTypeNetwork}
	outcome := app.runBackupCommandOutcome(ctx, cancel, dev, job.id, t.TempDir())
	if outcome.finalizeAutoAuth != nil {
		outcome.finalizeAutoAuth()
	}
	if outcome.Err == nil {
		t.Fatal("expected backup failure on ErrorCode 208")
	}

	if got := recv.unlockCount.Load(); got != 1 {
		t.Fatalf("unlock count = %d, want 1", got)
	}
	if got := recv.confirmCount.Load(); got != 0 {
		t.Fatalf("RT-01 VIOLATION: waiting_device + ErrorCode 208 emitted %d auth.confirmed callbacks, want 0", got)
	}
	if got := recv.abortCount.Load(); got != 1 {
		t.Fatalf("abort count = %d, want 1", got)
	}
	recv.mu.Lock()
	abortReason := recv.lastAbortReason
	recv.mu.Unlock()
	if abortReason != autoauth.AbortReasonDeviceLocked {
		t.Fatalf("abort reason = %q, want %q", abortReason, autoauth.AbortReasonDeviceLocked)
	}

	app.autoAuth.mu.RLock()
	rt := app.autoAuth.runtime["CONTROL"]
	app.autoAuth.mu.RUnlock()
	if rt.CooldownUntil.IsZero() || time.Until(rt.CooldownUntil) < 5*time.Hour {
		t.Fatalf("RT-02 VIOLATION: expected ~6h cooldown after unconfirmed unlock, got %v", rt.CooldownUntil)
	}

	// Verify auto_auth_unconfirmed urgent alert was sent.
	select {
	case msg := <-capture.ch:
		if msg.EventCode != "auto_auth_unconfirmed" {
			t.Fatalf("alert EventCode = %q, want auto_auth_unconfirmed", msg.EventCode)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto_auth_unconfirmed alert")
	}
}

func TestAutoAuthWatchdogPrimaryTransferAndZeroDeltaConfirmAndManualSkip(t *testing.T) {
	t.Run("primary_transfer_confirm", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}

		job := &backupJob{id: "job-transfer", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "transfer-ok.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.2\n" +
			"printf 'IOSBK_ACTIVITY 1 receiving\\n' >&2\n" +
			"printf 'IOSBK_PAYLOAD 1024\\n' >&2\n" +
			"printf 'IOSBK_ACTIVITY 1025 receiving\\n' >&2\n" +
			"printf 'Backup Successful.\\n'\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		outcome := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if outcome.finalizeAutoAuth != nil {
			outcome.finalizeAutoAuth()
		}
		if outcome.Err != nil {
			t.Fatalf("unexpected error: %v", outcome.Err)
		}
		if recv.unlockCount.Load() != 1 || recv.confirmCount.Load() != 1 {
			t.Fatalf("unlock=%d confirm=%d, want 1 and 1", recv.unlockCount.Load(), recv.confirmCount.Load())
		}
		recv.mu.Lock()
		trig := recv.lastConfirmTrig
		recv.mu.Unlock()
		if trig != autoauth.TriggerTransferStarted {
			t.Fatalf("confirm trigger = %q, want %q", trig, autoauth.TriggerTransferStarted)
		}
	})

	t.Run("zero_delta_completed_fallback", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}

		job := &backupJob{id: "job-zero-delta", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "zero-delta.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.2\n" +
			"printf 'Backup Successful.\\n'\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		outcome := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if outcome.finalizeAutoAuth != nil {
			outcome.finalizeAutoAuth()
		}
		if outcome.Err != nil {
			t.Fatalf("unexpected error: %v", outcome.Err)
		}
		if recv.unlockCount.Load() != 1 || recv.confirmCount.Load() != 1 {
			t.Fatalf("unlock=%d confirm=%d, want 1 and 1", recv.unlockCount.Load(), recv.confirmCount.Load())
		}
		recv.mu.Lock()
		trig := recv.lastConfirmTrig
		recv.mu.Unlock()
		if trig != autoauth.TriggerBackupCompleted {
			t.Fatalf("confirm trigger = %q, want %q", trig, autoauth.TriggerBackupCompleted)
		}
	})

	t.Run("manual_source_skipped_by_default", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}

		job := &backupJob{id: "job-manual", udid: "CONTROL", source: autoauth.SourceManual}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "manual.sh")
		body := "#!/bin/sh\nprintf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\nsleep 0.1\nprintf 'Backup Successful.\\n'\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		if recv.unlockCount.Load() != 0 {
			t.Fatalf("manual backup triggered unlock %d times, want 0 (default allowed_sources=[automatic])", recv.unlockCount.Load())
		}
	})

	t.Run("manual_unlock_during_grace_delay_cancels_dispatch", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 5
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}

		job := &backupJob{id: "job-grace", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "grace-cancel.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.1\n" +
			"printf 'IOSBK_ACTIVITY 512 receiving\\n' >&2\n" +
			"printf 'Backup Successful.\\n'\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		if recv.unlockCount.Load() != 0 {
			t.Fatalf("grace delay was not cancelled on manual unlock: unlockCount=%d", recv.unlockCount.Load())
		}
	})

	t.Run("http_423_fuse_locked_marks_runtime_and_alerts", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		recv.mu.Lock()
		recv.unlockStatusCode = http.StatusLocked
		recv.mu.Unlock()

		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		capture := &captureWaitingAuthNotifier{ch: make(chan notificationpkg.Message, 4)}
		notifMgr := newNotificationManager()
		defer notifMgr.Close()
		if err := notifMgr.AddNotifier(capture); err != nil {
			t.Fatal(err)
		}
		notifMgr.SetRules(map[string][]string{string(notificationSystemError): {capture.GetName()}})
		app.replaceNotificationManager(notifMgr)

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}

		job := &backupJob{id: "job-423", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "fuse-423.sh")
		body := "#!/bin/sh\nprintf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\nsleep 0.2\nexit 1\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}

		app.autoAuth.mu.RLock()
		rt := app.autoAuth.runtime["CONTROL"]
		app.autoAuth.mu.RUnlock()
		if !rt.FuseLocked || rt.FuseCount < 2 {
			t.Fatalf("expected runtime FuseLocked=true after 423, got %+v", rt)
		}
		select {
		case msg := <-capture.ch:
			if msg.EventCode != "auto_auth_fuse_locked" {
				t.Fatalf("alert EventCode = %q, want auto_auth_fuse_locked", msg.EventCode)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for auto_auth_fuse_locked alert")
		}
	})
}

func TestAutoAuthReviewRegressions(t *testing.T) {
	t.Run("receiving_seq_plus_1_before_208_never_confirms", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		job := &backupJob{id: "job-seq-208", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "seq-208.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.2\n" +
			"printf 'IOSBK_ACTIVITY 1 waiting_device\\n' >&2\n" +
			"printf 'IOSBK_ACTIVITY 3 receiving\\n' >&2\n" +
			"printf 'Backup [....] 1%%\\n'\n" +
			"printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\\n'\n" +
			"exit 1\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		if recv.confirmCount.Load() != 0 || recv.abortCount.Load() != 1 {
			t.Fatalf("confirm=%d abort=%d, want 0 and 1", recv.confirmCount.Load(), recv.abortCount.Load())
		}
	})

	t.Run("cooldown_persists_across_reload_and_skipped_job_does_not_extend", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		now := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
		app := newAutoAuthTestApp(t, recv)
		app.autoAuth.now = func() time.Time { return now }
		delay := 0
		cfg, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		})
		if err != nil {
			t.Fatal(err)
		}
		firstUntil := now.Add(6 * time.Hour)
		app.autoAuth.setCooldownForBinding("CONTROL", cfg.BindingID, firstUntil)

		// Reload into a fresh manager and confirm cooldown survives restart.
		reloaded := newAutoAuthManager(app.paths.AutoAuthConfigFile, app.secretStore, app.autoAuth.allowCIDRs, func() time.Time { return now.Add(time.Hour) })
		if err := reloaded.load(); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if got := reloaded.runtime["CONTROL"].CooldownUntil; !got.Equal(firstUntil) {
			t.Fatalf("reloaded CooldownUntil = %v, want %v", got, firstUntil)
		}

		// A job skipped during cooldown must NOT extend CooldownUntil on failure.
		app.autoAuth = reloaded
		s := app.newAutoAuthSession(&device{UDID: "CONTROL", Name: "Night iPhone"}, "job-skip")
		s.source = autoauth.SourceAutomatic
		s.onWaitingAuthorization(context.Background())
		s.onBackupFailed("device_locked", true)
		if got := app.autoAuth.runtime["CONTROL"].CooldownUntil; !got.Equal(firstUntil) {
			t.Fatalf("CooldownUntil extended to %v, want preserved %v", got, firstUntil)
		}
	})

	t.Run("corrupt_config_blocks_overwrite_and_trailing_json_rejected", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)

		// Trailing JSON value rejected on import.
		valid, _ := json.Marshal(autoAuthImportRequest{Bundle: sampleBundle("CONTROL", recv), RiskAcknowledged: true})
		trailing := append(append([]byte{}, valid...), []byte(` {"extra":true}`)...)
		rr := authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", trailing)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("trailing JSON returned %d, want 400", rr.Code)
		}

		// Corrupted disk file sets loadErr and prevents overwrites.
		if err := os.WriteFile(app.paths.AutoAuthConfigFile, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := app.autoAuth.load(); err == nil {
			t.Fatal("expected load error for corrupt config")
		}
		rr = authedAutoAuthReq(app, http.MethodPost, "/api/auto-auth/devices/CONTROL/import", valid)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("import after load error returned %d, want 503", rr.Code)
		}
		diskAfter, _ := os.ReadFile(app.paths.AutoAuthConfigFile)
		if string(diskAfter) != "{corrupt" {
			t.Fatalf("corrupt config file was overwritten: %q", string(diskAfter))
		}
	})

	t.Run("probe_rejects_mismatched_key_id", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		b := sampleBundle("CONTROL", recv)
		b.KeyID = "k2" // mock status returns k1
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{Bundle: b, RiskAcknowledged: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := app.autoAuth.probeDevice(context.Background(), "CONTROL"); err == nil {
			t.Fatal("expected probe failure when receiver status lacks matching key_id")
		}
	})

	t.Run("cross_stream_waiting_then_preparing_then_waiting_still_dispatches", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		s := app.newAutoAuthSession(&device{UDID: "CONTROL", Name: "Night iPhone"}, "job-cross")
		s.source = autoauth.SourceAutomatic
		// Simulate delay > 0 interrupted by out-of-order preparing, then real waiting_authorization.
		oneSec := 1
		if _, err := app.autoAuth.patchDevice("CONTROL", autoAuthPatchRequest{PreUnlockDelaySec: &oneSec}); err != nil {
			t.Fatal(err)
		}
		s.onWaitingAuthorization(context.Background())
		s.onPhaseLeaveWaitingAuth()
		zeroSec := 0
		if _, err := app.autoAuth.patchDevice("CONTROL", autoAuthPatchRequest{PreUnlockDelaySec: &zeroSec}); err != nil {
			t.Fatal(err)
		}
		s.onWaitingAuthorization(context.Background())
		select {
		case <-recv.unlockNotifyCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for recovered unlock dispatch")
		}
		s.onBackupCompleted()
		if recv.unlockCount.Load() != 1 {
			t.Fatalf("unlock count = %d, want 1 after cross-stream waiting_authorization recovery", recv.unlockCount.Load())
		}
	})

	t.Run("replace_preserves_disabled_and_cooldown_and_fuse_lock_persists", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
		app := newAutoAuthTestApp(t, recv)
		app.autoAuth.now = func() time.Time { return now }

		enabledFalse := false
		delay10 := 10
		cfg, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			Enabled:           &enabledFalse,
			AllowedSources:    []string{autoauth.SourceAutomatic, autoauth.SourceManual},
			PreUnlockDelaySec: &delay10,
		})
		if err != nil {
			t.Fatal(err)
		}
		cooldownUntil := now.Add(6 * time.Hour)
		app.autoAuth.setCooldownForBinding("CONTROL", cfg.BindingID, cooldownUntil)

		// Replace without explicit enabled/sources/delay must preserve existing policy and cooldown.
		replaced, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:           sampleBundle("CONTROL", recv),
			RiskAcknowledged: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if replaced.Enabled || replaced.PreUnlockDelaySec != 10 || len(replaced.AllowedSources) != 2 {
			t.Fatalf("replace lost existing policy: %+v", replaced)
		}
		if replaced.CooldownUntil == nil || !replaced.CooldownUntil.Equal(cooldownUntil) {
			t.Fatalf("replace cleared active cooldown: %v", replaced.CooldownUntil)
		}

		// Known fuse lock persisted via probe survives manager reload.
		recv.mu.Lock()
		recv.fuseCount = 2
		recv.fuseLocked = true
		recv.mu.Unlock()
		if _, err := app.autoAuth.probeDevice(context.Background(), "CONTROL"); err != nil {
			t.Fatalf("probeDevice: %v", err)
		}
		reloaded := newAutoAuthManager(app.paths.AutoAuthConfigFile, app.secretStore, app.autoAuth.allowCIDRs, func() time.Time { return now.Add(time.Minute) })
		if err := reloaded.load(); err != nil {
			t.Fatal(err)
		}
		if !reloaded.runtime["CONTROL"].FuseLocked || reloaded.runtime["CONTROL"].FuseCount != 2 {
			t.Fatalf("reloaded fuse state = %+v, want FuseLocked=true FuseCount=2", reloaded.runtime["CONTROL"])
		}
	})

	t.Run("empty_batch_framing_1_receiving_to_5_waiting_device_never_confirms", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		job := &backupJob{id: "job-empty-batch", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "empty-batch.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.2\n" +
			"printf 'IOSBK_ACTIVITY 1 receiving\\n' >&2\n" +
			"printf 'IOSBK_ACTIVITY 5 waiting_device\\n' >&2\n" +
			"printf 'ErrorCode 208: Device locked (MBErrorDomain/208)\\n'\n" +
			"exit 1\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		if recv.confirmCount.Load() != 0 || recv.abortCount.Load() != 1 {
			t.Fatalf("empty batch framing confirmed=%d aborted=%d, want 0 and 1", recv.confirmCount.Load(), recv.abortCount.Load())
		}
	})

	t.Run("terminal_backup_successful_cancels_pending_grace_unlock", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute

		delay := 1
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		job := &backupJob{id: "job-terminal-cancel", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		// Non-native output prints passcode prompt then immediately Backup Successful.,
		// but process cleanup takes longer than the 1s grace delay.
		script := filepath.Join(t.TempDir(), "terminal-cancel.sh")
		body := "#!/bin/sh\n" +
			"printf '*** Waiting for passcode to be entered on the device ***\\n'\n" +
			"printf 'Backup Successful.\\n'\n" +
			"sleep 1.3\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		if recv.unlockCount.Load() != 0 {
			t.Fatalf("unlock dispatched %d times after Backup Successful., want 0", recv.unlockCount.Load())
		}
	})

	t.Run("waiting_device_stall_aborts_with_backup_failed_not_authorization_timeout", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		app := newAutoAuthTestApp(t, recv)
		app.paths.BackupBase = t.TempDir()
		app.runtimeConfig.BackupPreparationTimeout = 600 * time.Millisecond
		app.runtimeConfig.BackupAuthorizationTimeout = 2 * time.Minute
		app.runtimeConfig.BackupInactivityTimeout = 2 * time.Minute

		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		job := &backupJob{id: "job-waitdev-stall", udid: "CONTROL", source: autoauth.SourceAutomatic}
		app.mu.Lock()
		app.backupJobs["CONTROL"] = job
		app.mu.Unlock()

		script := filepath.Join(t.TempDir(), "waitdev-stall.sh")
		body := "#!/bin/sh\n" +
			"printf 'IOSBK_ACTIVITY 0 waiting_authorization\\n' >&2\n" +
			"sleep 0.4\n" +
			"printf 'IOSBK_ACTIVITY 1 waiting_device\\n' >&2\n" +
			"sleep 5\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		app.backupCommand = func(ctx context.Context, _ string, _ ...string) *execCmd {
			return newExecCmd(ctx, script)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		out := app.runBackupCommandOutcome(ctx, cancel, &device{UDID: "CONTROL", Name: "Night iPhone"}, job.id, t.TempDir())
		if out.finalizeAutoAuth != nil {
			out.finalizeAutoAuth()
		}
		recv.mu.Lock()
		reason := recv.lastAbortReason
		recv.mu.Unlock()
		if reason != autoauth.AbortReasonBackupFailed {
			t.Fatalf("waiting_device stall abort reason = %q (err=%v unlock=%d abort=%d), want %q", reason, out.Err, recv.unlockCount.Load(), recv.abortCount.Load(), autoauth.AbortReasonBackupFailed)
		}
	})

	t.Run("unlock_response_fuse_count_2_persists_locked_state_immediately", func(t *testing.T) {
		recv := newMockAutoAuthReceiver(t)
		recv.mu.Lock()
		recv.fuseCount = 1 // next accepted unlock will return fuse_count=2
		recv.mu.Unlock()
		app := newAutoAuthTestApp(t, recv)
		delay := 0
		if _, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{
			Bundle:            sampleBundle("CONTROL", recv),
			RiskAcknowledged:  true,
			PreUnlockDelaySec: &delay,
		}); err != nil {
			t.Fatal(err)
		}
		s := app.newAutoAuthSession(&device{UDID: "CONTROL", Name: "Night iPhone"}, "job-fuse2")
		s.source = autoauth.SourceAutomatic
		s.onWaitingAuthorization(context.Background())
		select {
		case <-recv.unlockNotifyCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for unlock dispatch")
		}
		s.wg.Wait()

		reloaded := newAutoAuthManager(app.paths.AutoAuthConfigFile, app.secretStore, app.autoAuth.allowCIDRs, nil)
		if err := reloaded.load(); err != nil {
			t.Fatal(err)
		}
		rt := reloaded.runtime["CONTROL"]
		if !rt.FuseLocked || rt.FuseCount != 2 {
			t.Fatalf("persisted fuse state after unlock fuse_count=2 = %+v, want FuseLocked=true FuseCount=2", rt)
		}
	})

	t.Run("revoke_during_confirm_retry_stops_old_companion_callbacks", func(t *testing.T) {
		hmacKey, _ := webhooksig.ParseSecret(testAutoAuthHMAC)
		var confirmHits atomic.Int32
		firstHit := make(chan struct{}, 1)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/auth/confirmed" {
				if confirmHits.Add(1) == 1 {
					select {
					case firstHit <- struct{}{}:
					default:
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(autoauth.ConfirmedResponse{Status: "ok", FuseCount: 0, FuseLocked: false})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
		spki := netguard.FormatSPKIPin(sum)
		u, _ := url.Parse(srv.URL)
		app := newAutoAuthTestApp(t, nil)
		app.autoAuth.confirmRetry = 250 * time.Millisecond
		app.autoAuth.clientFactory = func(cc autoauth.ClientConfig) (*autoauth.Client, error) {
			cc.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, u.Host)
			}
			return autoauth.NewClient(cc)
		}
		_ = hmacKey
		b := autoauth.PairingBundle{
			SchemaVersion: 1,
			Receiver:      "esp32c3-ble-hid",
			Endpoint:      "https://192.168.50.42:" + u.Port(),
			TLSMode:       autoauth.TLSModePinnedSPKI,
			SPKISHA256:    spki,
			ReplayMode:    autoauth.ReplayModeTimestamp,
			DeviceIDHash:  autoauth.DeviceIDHash("CONTROL"),
			KeyID:         "k1",
			PasscodeMode:  autoauth.PasscodeModeNumeric6,
			ShareB:        testAutoAuthShareB,
			HMACSecret:    testAutoAuthHMAC,
		}
		cfg, err := app.autoAuth.importBundle("CONTROL", autoAuthImportRequest{Bundle: b, RiskAcknowledged: true})
		if err != nil {
			t.Fatal(err)
		}
		s := app.newAutoAuthSession(&device{UDID: "CONTROL", Name: "Night iPhone"}, "job-revoke-retry")
		done := make(chan bool, 1)
		go func() {
			done <- s.sendConfirmed(cfg, autoauth.TriggerTransferStarted, 3)
		}()
		select {
		case <-firstHit:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first confirm attempt")
		}
		if err := app.autoAuth.revokeDevice("CONTROL"); err != nil {
			t.Fatalf("revokeDevice: %v", err)
		}
		select {
		case ok := <-done:
			if ok {
				t.Fatal("sendConfirmed unexpectedly succeeded after revoke")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("sendConfirmed did not cancel promptly on revoke")
		}
		if got := confirmHits.Load(); got != 1 {
			t.Fatalf("confirmHits = %d, want 1 (no retry after revoke)", got)
		}
	})
}
