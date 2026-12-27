package app

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	return filepath.Join(os.TempDir(), fmt.Sprintf("iosbk-remote-%d", os.Geteuid()), "usbmuxd-remote")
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
	// 公开免登录端点：在获取连接器锁前按 IP 限流，防止暴力枚举 8 位配对码。
	ip := remoteHostIP(r.RemoteAddr)
	now := app.connectorExchangeGuard.currentTime(app.nowTime)
	if !app.connectorExchangeGuard.allow(ip, now) {
		seconds := app.connectorExchangeGuard.retryAfterSeconds(ip, now)
		if seconds < 1 {
			seconds = int(hookFailWindow.Seconds())
		}
		minutes := (seconds + 59) / 60
		if minutes < 1 {
			minutes = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeJSON(w, http.StatusTooManyRequests, apiMessage(w, i18n.HookRateLimited, map[string]any{"minutes": minutes}, true))
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		if app.connectorExchangeGuard.fail(ip, now) {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.exchange_rate_limited ip=%q", ip))
		}
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	sid, token, err := app.connector.ExchangeCode(strings.TrimSpace(body.Code), app.nowTime())
	if err != nil {
		if app.connectorExchangeGuard.fail(ip, now) {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.exchange_rate_limited ip=%q", ip))
		}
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
	app.broadcastStatus()
	writeJSON(w, http.StatusOK, map[string]string{"session_id": sid, "token": token})
}

func (app *application) connectorStatusSnapshot() *connector.SessionView {
	if !app.remoteBridgeEnabled() || app.connector == nil {
		return nil
	}
	return app.connector.Snapshot(app.nowTime())
}

type connectorTunnelView struct {
	SessionID   string   `json:"session_id"`
	Hostname    string   `json:"hostname,omitempty"`
	OS          string   `json:"os,omitempty"`
	Arch        string   `json:"arch,omitempty"`
	Version     string   `json:"version,omitempty"`
	RemoteAddr  string   `json:"remote_addr,omitempty"`
	ConnectedAt string   `json:"connected_at,omitempty"`
	DeviceCount int      `json:"device_count"`
	Devices     []string `json:"devices,omitempty"`
}

func (app *application) activeConnectorTunnelSnapshot() *connector.TunnelInfo {
	if !app.remoteBridgeEnabled() || app.connector == nil {
		return nil
	}
	return app.connector.ActiveTunnel()
}

// decorateActiveConnectorsUnsafe 在持有 app.mu.RLock() 下为当前活跃连接器补充已桥接设备列表。
func (app *application) decorateActiveConnectorsUnsafe(active *connector.TunnelInfo) []connectorTunnelView {
	if active == nil {
		return nil
	}
	var names []string
	for udid, d := range app.devices {
		if d == nil || !d.remoteConnection || !d.IsOnline || app.isDeviceRemovedUnsafe(udid) || app.deviceRemovalPending[udid] {
			continue
		}
		label := strings.TrimSpace(d.Name)
		if label == "" {
			if cfg := app.configs[udid]; cfg != nil && strings.TrimSpace(cfg.Name) != "" {
				label = strings.TrimSpace(cfg.Name)
			} else if len(udid) > 8 {
				label = udid[:8] + "..."
			} else {
				label = udid
			}
		}
		names = append(names, label)
	}
	sort.Strings(names)
	return []connectorTunnelView{{
		SessionID:   active.SessionID,
		Hostname:    active.Hostname,
		OS:          active.OS,
		Arch:        active.Arch,
		Version:     active.Version,
		RemoteAddr:  active.RemoteAddr,
		ConnectedAt: active.ConnectedAt,
		DeviceCount: len(names),
		Devices:     names,
	}}
}

func remoteHostIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}
	return host
}

func (app *application) handleConnectorDisconnect(w http.ResponseWriter, r *http.Request) {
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
	var expectedSessionID string
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err != nil {
			writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
			return
		}
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			var body struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal([]byte(trimmed), &body); err != nil {
				writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
				return
			}
			expectedSessionID = strings.TrimSpace(body.SessionID)
		}
	}
	tunnel, ok := app.connector.DisconnectActiveTunnel(expectedSessionID)
	if ok && tunnel != nil {
		app.addInfoLog("SYSTEM", "event=connector.disconnect_requested")
		_ = tunnel.WriteClose(1000, "disconnected")
		_ = tunnel.Close()
	}
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": ok})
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
		if status == http.StatusUpgradeRequired {
			w.Header().Set("Sec-WebSocket-Version", "13")
		}
		writeError(w, status, i18n.InvalidRequest)
		return
	}
	token := extractBearerToken(r)
	now := app.nowTime()
	sid, err := app.connector.ReserveTunnel(token, now)
	if err != nil {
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
		// 两阶段断连：先下线 bridge 并保持槽位锁定，待旧 socket 删除及状态清理完毕后再释放槽位。
		detached := app.connector.BeginDetachTunnel(sid, i18n.ConnectorDisconnected, "")
		defer app.connector.FinishDetachTunnel(sid)
		_ = conn.Close()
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
	app.connector.SetTunnelInfo(sid, connector.TunnelInfo{
		SessionID:   sid,
		Hostname:    claim.Hostname,
		OS:          claim.OS,
		Arch:        claim.Arch,
		Version:     claim.Version,
		RemoteAddr:  remoteHostIP(r.RemoteAddr),
		ConnectedAt: app.inDeploymentTime(app.nowTime()).Format(time.RFC3339),
	})
	conn.SetReadTimeout(3 * app.connectorHeartbeat())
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
		app.scheduleRemotePairing(true)
		app.retryConnectorWiFiSync()
	}()
}

func (app *application) remoteBridgeDisconnected() {
	app.connectionPublishMu.Lock()
	defer app.connectionPublishMu.Unlock()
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
	wg.Add(3)
	ready.Add(1)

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
			case msg := <-bridge.Outbound():
				var err error
				switch msg.Type {
				case connector.BridgeMsgOpen:
					err = conn.WriteAppFrame(connector.FrameMuxOpen, connector.EncodeStreamBody(msg.StreamID, nil))
				case connector.BridgeMsgData:
					err = conn.WriteAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(msg.StreamID, msg.Data))
				case connector.BridgeMsgClose:
					err = conn.WriteAppFrame(connector.FrameMuxClose, connector.EncodeStreamBody(msg.StreamID, nil))
				}
				if err != nil {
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
				// 短生命周期的 idevice* 命令先关本地 socket 时仅拆该流，不中断整条隧道；
				// CloseStream 会唤醒 pumpOut，按 FIFO 顺序在数据后补发 FrameMuxClose。
				bridge.CloseStream(streamID)
			}
		case connector.FrameMuxClose:
			streamID, _, ok := connector.SplitStreamBody(body)
			if !ok {
				stop()
				break loop
			}
			if streamID != connector.ControlStreamID {
				bridge.CloseRemoteStream(streamID)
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
		// 仅在当前隧道上已完成配对校验后再同步桌面配对记录，避免提前落盘电脑上的失效旧记录。
		if app.deviceOperationStates[udid].PairingState != pairingStatePaired {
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
			app.connector.MarkPairRecordRetryable([]string{canonicalUDID})
			app.connector.SetSessionWarning(i18n.ConnectorPairRecordSaveFailed, err.Error())
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=connector.pair_record_write_failed error=%v", err))
			app.broadcastStatus()
			return
		}
		app.connector.MarkPairRecordInstalled(canonicalUDID)
		clearedWarn := app.connector.ClearSessionWarning(i18n.ConnectorPairRecordSaveFailed)
		if !created {
			if clearedWarn {
				app.broadcastStatus()
			}
			app.addInfoLog(canonicalUDID, "event=connector.pair_record_preserved_existing")
			return
		}
		app.addInfoLog(canonicalUDID, fmt.Sprintf("event=connector.pair_record_installed bytes=%d", len(raw)))
		app.requestConnectionRefresh()
		if clearedWarn {
			app.broadcastStatus()
		}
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
