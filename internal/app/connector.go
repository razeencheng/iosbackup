package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/connector"
	"iosbackup/internal/i18n"
	"iosbackup/internal/persistence"
)

const (
	connectionRemote           = 2
	connectorClaimTimeout      = 15 * time.Second
	connectorHeartbeatInterval = 25 * time.Second
)

func (app *application) remoteBridgeEnabled() bool {
	return app.runtimeConfig.ConnectorEnabled
}

func (app *application) remoteDeviceConnected() bool {
	return app.connector != nil && app.connector.HasBridge()
}

func (app *application) remoteBridgeSocketPath() string {
	if app.remoteSocketPath != "" {
		return app.remoteSocketPath
	}
	return filepath.Join(dirRun, "usbmuxd-remote")
}

func (app *application) remoteIdeviceEnvVars() []string {
	return []string{"USBMUXD_SOCKET_ADDRESS=UNIX:" + app.remoteBridgeSocketPath()}
}

func (app *application) connectorHeartbeat() time.Duration {
	if app.connectorHeartbeatInterval > 0 {
		return app.connectorHeartbeatInterval
	}
	return connectorHeartbeatInterval
}

func (app *application) connectorTokenKey() ([]byte, error) {
	csrf := app.csrfManager
	if csrf == nil {
		return nil, errors.New("connector token key unavailable: csrf manager not initialized")
	}
	secret := csrf.Token()
	if secret == "" {
		return nil, errors.New("connector token key unavailable: empty csrf secret")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("iosbackup-connector-ws-v1"))
	return mac.Sum(nil), nil
}

func (app *application) signConnectorToken(sessionID string, now time.Time) (string, error) {
	key, err := app.connectorTokenKey()
	if err != nil {
		return "", err
	}
	claims := map[string]any{"sid": sessionID, "exp": now.Add(connector.SessionTTL).Unix()}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (app *application) verifyConnectorToken(token string, now time.Time) (string, bool) {
	key, err := app.connectorTokenKey()
	if err != nil {
		return "", false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return "", false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	given, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || subtle.ConstantTimeCompare(expected, given) != 1 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var claims struct {
		SID string `json:"sid"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.SID == "" || claims.Exp <= now.Unix() {
		return "", false
	}
	return claims.SID, true
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

type connectorSessionResponse struct {
	SessionID       string `json:"session_id"`
	Code            string `json:"code"`
	ExpiresAt       string `json:"expires_at"`
	Version         string `json:"version"`
	DownloadBaseURL string `json:"download_base_url,omitempty"`
}

func (app *application) handleConnectorSessionCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.ConnectorDisabled)
		return
	}
	now := app.nowTime()
	id, code, expiresAt, err := app.connector.CreateSession(now)
	if err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.ConnectorSessionConflict)
		return
	}
	app.addInfoLog("SYSTEM", "event=connector.session_created")
	writeJSON(w, http.StatusCreated, connectorSessionResponse{
		SessionID:       id,
		Code:            code,
		ExpiresAt:       app.inDeploymentTime(expiresAt).Format(time.RFC3339),
		Version:         buildinfo.Version,
		DownloadBaseURL: app.runtimeConfig.ConnectorDownloadBaseURL,
	})
}

func (app *application) handleConnectorSessionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.ConnectorDisabled)
		return
	}
	id := extractUDIDFromPath(r.URL.Path, "/api/connector/session/")
	view, ok := app.connector.GetSession(id, app.nowTime())
	if !ok {
		writeError(w, http.StatusNotFound, i18n.NotFound)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (app *application) handleConnectorExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.ConnectorDisabled)
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	sid, token, err := app.connector.ExchangeCode(strings.TrimSpace(body.Code), app.nowTime(), app.signConnectorToken)
	if err != nil {
		switch {
		case errors.Is(err, connector.ErrSessionConsumed):
			writeError(w, http.StatusConflict, i18n.ConnectorCodeConsumed)
		case errors.Is(err, connector.ErrSessionExpired):
			writeError(w, http.StatusGone, i18n.ConnectorCodeExpired)
		case errors.Is(err, connector.ErrSessionNotFound):
			writeError(w, http.StatusNotFound, i18n.ConnectorCodeInvalid)
		default:
			writeOperationError(w, http.StatusInternalServerError, err, i18n.OperationFailed)
		}
		return
	}
	app.addInfoLog("SYSTEM", "event=connector.code_exchanged")
	writeJSON(w, http.StatusOK, map[string]string{"session_id": sid, "token": token})
}

func (app *application) connectorStatusSnapshot() *connector.SessionView {
	if !app.remoteBridgeEnabled() || app.connector == nil {
		return nil
	}
	return app.connector.Snapshot(app.nowTime())
}

func (app *application) handleConnectorWS(w http.ResponseWriter, r *http.Request) {
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.ConnectorDisabled)
		return
	}
	if status, err := connector.ValidateUpgradeRequest(r); err != nil {
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, status, i18n.MethodNotAllowed)
			return
		}
		writeError(w, status, i18n.InvalidRequest)
		return
	}
	token := extractBearerToken(r)
	now := app.nowTime()
	sid, ok := app.verifyConnectorToken(token, now)
	if !ok {
		writeError(w, http.StatusUnauthorized, i18n.Unauthenticated)
		return
	}
	if err := app.connector.ReserveTunnel(sid, token, now); err != nil {
		if errors.Is(err, connector.ErrTunnelBusy) {
			writeError(w, http.StatusConflict, i18n.Busy)
			return
		}
		writeError(w, http.StatusUnauthorized, i18n.Unauthenticated)
		return
	}

	conn, err := connector.Upgrade(w, r)
	if err != nil {
		app.connector.AbortReservation(sid, i18n.ConnectorClaimFailed, "")
		app.broadcastStatus()
		return
	}
	bridge := connector.NewBridge(app.remoteBridgeSocketPath())
	if err := app.connector.AttachTunnel(sid, conn, bridge); err != nil {
		_ = conn.Close()
		app.connector.AbortReservation(sid, i18n.ConnectorClaimFailed, "")
		app.broadcastStatus()
		return
	}
	app.addInfoLog("SYSTEM", "event=connector.tunnel_connected")
	defer func() {
		_ = conn.Close()
		detached := app.connector.DetachTunnel(sid, i18n.ConnectorDisconnected, "")
		if detached != nil {
			_ = detached.Close()
		}
		app.resetConnectorWiFiSyncAttempts()
		app.remoteBridgeDisconnected()
		app.broadcastStatus()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(connectorClaimTimeout))
	frameType, body, err := conn.ReadAppFrame()
	if err != nil || frameType != connector.FrameClaim {
		app.connector.SetSessionFailed(sid, i18n.ConnectorClaimFailed, "")
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.claim_failed error=%v", err))
		return
	}
	var claim connector.ClaimPayload
	if err := json.Unmarshal(body, &claim); err != nil || claim.SessionID != sid {
		app.connector.SetSessionFailed(sid, i18n.ConnectorClaimFailed, "")
		app.addWarnLog("SYSTEM", "event=connector.claim_rejected reason=session_mismatch")
		return
	}
	if claim.ProtocolVersion != connector.ProtocolVersion {
		detail := fmt.Sprintf("connector protocol version %d is incompatible with server protocol version %d", claim.ProtocolVersion, connector.ProtocolVersion)
		ack, _ := json.Marshal(connector.ClaimAckPayload{
			OK:              false,
			ProtocolVersion: connector.ProtocolVersion,
			Error:           detail,
		})
		_ = conn.WriteAppFrame(connector.FramePong, ack)
		app.connector.SetSessionFailed(sid, i18n.ConnectorProtocolMismatch, detail)
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.protocol_mismatch client=%d server=%d", claim.ProtocolVersion, connector.ProtocolVersion))
		return
	}
	ack, _ := json.Marshal(connector.ClaimAckPayload{OK: true, ProtocolVersion: connector.ProtocolVersion})
	if err := conn.WriteAppFrame(connector.FramePong, ack); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	app.broadcastStatus()

	if err := bridge.Start(); err != nil {
		app.connector.SetSessionFailed(sid, i18n.OperationFailed, "")
		app.addErrorLog("SYSTEM", fmt.Sprintf("event=connector.bridge_start_failed error=%v", err))
		return
	}
	app.runConnectorTunnel(conn, bridge, app.remoteBridgeConnected)
}

func (app *application) remoteBridgeConnected() {
	app.mu.Lock()
	s := &app.connectionServices[connectionRemote]
	s.generation++
	s.graceUntil = app.nowTime().Add(connectionStartupGrace)
	s.health = "unknown"
	s.failures = 0
	app.connectionRevision++
	app.requestConnectionRefreshUnsafe()
	app.mu.Unlock()
	go func() {
		app.scanConnection(app.rootCtx, connectionRemote, false)
		app.broadcastStatus()
		app.requestConnectorPairRecords()
		app.pairRemoteDevices()
		app.retryConnectorWiFiSync()
	}()
}

func (app *application) remoteBridgeDisconnected() {
	app.mu.Lock()
	s := &app.connectionServices[connectionRemote]
	s.generation++
	s.scan = connectionScan{}
	s.health = "unknown"
	s.failures = 0
	app.connectionRevision++
	revision := app.connectionRevision
	usb, network, valid := app.connectionListsUnsafe()
	app.requestConnectionRefreshUnsafe()
	app.mu.Unlock()
	app.applyPresenceSnapshotValid(mergeDeviceLists(usb, network), network, app.nowTime(), valid, revision)
}

func (app *application) runConnectorTunnel(conn *connector.WSConn, bridge *connector.Bridge, onReady func()) {
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			_ = conn.Close()
		})
	}

	var wg sync.WaitGroup
	var ready sync.WaitGroup
	wg.Add(4)
	ready.Add(2)

	go func() {
		defer wg.Done()
		select {
		case <-app.rootCtx.Done():
			stop()
		case <-done:
		}
	}()

	go func() {
		defer wg.Done()
		defer stop()
		ticker := time.NewTicker(app.connectorHeartbeat())
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := conn.WriteAppFrame(connector.FramePing, nil); err != nil {
					return
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer stop()
		ready.Done()
		for {
			select {
			case <-done:
				return
			case ev := <-bridge.Events():
				switch ev.Type {
				case connector.BridgeEventOpen:
					if err := conn.WriteAppFrame(connector.FrameMuxOpen, connector.EncodeStreamBody(ev.StreamID, nil)); err != nil {
						return
					}
				case connector.BridgeEventClose:
					if err := conn.WriteAppFrame(connector.FrameMuxClose, connector.EncodeStreamBody(ev.StreamID, nil)); err != nil {
						return
					}
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer stop()
		ready.Done()
		for {
			select {
			case <-done:
				return
			case chunk := <-bridge.DataOut():
				if err := conn.WriteAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(chunk.StreamID, chunk.Data)); err != nil {
					return
				}
			}
		}
	}()

	ready.Wait()
	if onReady != nil {
		onReady()
	}

loop:
	for {
		frameType, body, err := conn.ReadAppFrame()
		if err != nil {
			break
		}
		switch frameType {
		case connector.FrameMuxData:
			streamID, data, ok := connector.SplitStreamBody(body)
			if !ok {
				stop()
				break loop
			}
			if streamID == connector.ControlStreamID {
				app.handleConnectorControlMessage(data)
				continue
			}
			if !bridge.WriteData(streamID, data) {
				// Short-lived idevice* tools close their unix socket first;
				// tear down only that stream rather than the whole tunnel.
				bridge.CloseStream(streamID)
				if err := conn.WriteAppFrame(connector.FrameMuxClose, connector.EncodeStreamBody(streamID, nil)); err != nil {
					stop()
					break loop
				}
			}
		case connector.FrameMuxClose:
			streamID, _, ok := connector.SplitStreamBody(body)
			if !ok {
				stop()
				break loop
			}
			if streamID != connector.ControlStreamID {
				bridge.CloseStream(streamID)
			}
		}
	}
	stop()
	wg.Wait()
	app.addInfoLog("SYSTEM", "event=connector.tunnel_closed")
}

func (app *application) requestConnectorPairRecords() {
	if !app.remoteBridgeEnabled() || app.connector == nil {
		return
	}
	app.mu.RLock()
	var candidates []string
	for udid, d := range app.devices {
		if d == nil || !d.remoteConnection || !d.IsOnline {
			continue
		}
		candidates = append(candidates, udid)
	}
	app.mu.RUnlock()

	if len(candidates) == 0 {
		return
	}
	var missing []string
	lockdownDir := app.lockdownPath()
	for _, udid := range candidates {
		if _, err := os.Stat(filepath.Join(lockdownDir, udid+".plist")); err != nil {
			missing = append(missing, udid)
		}
	}
	toRequest, tunnel := app.connector.BeginPairRecordRequest(missing)
	if tunnel == nil || len(toRequest) == 0 {
		return
	}
	raw, err := json.Marshal(map[string]any{"op": "need-pair-records", "udids": toRequest})
	if err != nil {
		app.connector.MarkPairRecordRetryable(toRequest)
		return
	}
	if err := tunnel.WriteAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(connector.ControlStreamID, raw)); err != nil {
		app.connector.MarkPairRecordRetryable(toRequest)
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_request_failed error=%v", err))
		return
	}
	app.addInfoLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_requested count=%d", len(toRequest)))
}

func (app *application) handleConnectorControlMessage(data []byte) {
	var msg struct {
		Op    string   `json:"op"`
		UDID  string   `json:"udid"`
		UDIDs []string `json:"udids"`
		Plist string   `json:"plist"`
		Kind  string   `json:"kind"`
		Error string   `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	switch msg.Op {
	case "pair-record":
		raw, err := base64.StdEncoding.DecodeString(msg.Plist)
		if err != nil {
			app.addWarnLog("SYSTEM", "event=connector.pair_record_invalid reason=base64")
			return
		}
		if err := connector.ValidatePairRecord(msg.UDID, raw); err != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_rejected error=%v", err))
			return
		}
		canonicalUDID, ok := app.connector.MatchRequestedPairRecord(msg.UDID)
		if !ok {
			app.addWarnLog("SYSTEM", "event=connector.pair_record_rejected reason=unrequested")
			return
		}
		target := filepath.Join(app.lockdownPath(), canonicalUDID+".plist")
		created, err := persistence.CreatePrivateFile(target, raw)
		if err != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_write_failed error=%v", err))
			return
		}
		app.connector.MarkPairRecordInstalled(canonicalUDID)
		if !created {
			app.addInfoLog(canonicalUDID, "event=connector.pair_record_preserved_existing")
			return
		}
		app.addInfoLog(canonicalUDID, fmt.Sprintf("event=connector.pair_record_installed bytes=%d", len(raw)))
		app.requestConnectionRefresh()
	case "pair-record-error":
		if msg.Kind == "missing" {
			app.connector.MarkPairRecordRetryable(msg.UDIDs)
			return
		}
		app.connector.MarkPairRecordUnrecoverable(msg.UDIDs)
		detail := strings.TrimSpace(msg.Error)
		app.connector.SetSessionWarning(i18n.ConnectorPairRecordPermission, detail)
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_unavailable detail=%s", detail))
		app.broadcastStatus()
	}
}

func (app *application) lockdownPath() string {
	if app.lockdownDir != "" {
		return app.lockdownDir
	}
	return dirLockdown
}
