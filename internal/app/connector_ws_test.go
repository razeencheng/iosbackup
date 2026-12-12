package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"iosbackup/internal/connector"
	"iosbackup/internal/i18n"
)

func TestConnectorExchangeAndWSAuthContract(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }

	mux := http.NewServeMux()
	mux.HandleFunc("/api/connector/exchange", app.handleConnectorExchange)
	mux.HandleFunc("/connector/ws", app.handleConnectorWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	_, code, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	resp, err := http.Post(srv.URL+"/api/connector/exchange", "application/json", strings.NewReader(`{"code":"00000000"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("invalid code status=%d, want 404", resp.StatusCode)
	}

	resp, err = http.Post(srv.URL+"/api/connector/exchange", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Token     string `json:"token"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || payload.Token == "" {
		t.Fatalf("exchange failed: status=%d payload=%+v", resp.StatusCode, payload)
	}

	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	if _, _, err := wsTestDial(base+"/connector/ws?token="+payload.Token, ""); err == nil {
		t.Fatal("query string token must be rejected")
	}

	plainReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/connector/ws", nil)
	plainReq.Header.Set("Authorization", "Bearer "+payload.Token)
	plainResp, err := http.DefaultClient.Do(plainReq)
	if err != nil {
		t.Fatal(err)
	}
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-WS GET status=%d, want 400", plainResp.StatusCode)
	}
}

func TestConnectorTunnelEndToEndAndSingleUseToken(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }

	sid, code, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.connector.ExchangeCode(code, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(app.handleConnectorWS))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, hdr, err := wsTestDial(base+"/connector/ws", token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	if hdr.Get("Sec-WebSocket-Version") != "" {
		conn.Close()
		t.Fatalf("101 response must not include non-standard Sec-WebSocket-Version: %q", hdr.Get("Sec-WebSocket-Version"))
	}

	tunnel := &testTunnel{ws: conn}
	claimBody, _ := json.Marshal(connector.ClaimPayload{SessionID: sid, ProtocolVersion: connector.ProtocolVersion})
	if err := tunnel.writeAppFrame(connector.FrameClaim, claimBody); err != nil {
		conn.Close()
		t.Fatalf("send claim: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	ft, ackRaw, err := tunnel.readAppFrame()
	if err != nil {
		conn.Close()
		t.Fatalf("await claim ack: %v", err)
	}
	if ft != connector.FramePong {
		conn.Close()
		t.Fatalf("expected FramePong ack, got %#x", ft)
	}
	var ack connector.ClaimAckPayload
	if err := json.Unmarshal(ackRaw, &ack); err != nil || !ack.OK || ack.ProtocolVersion != connector.ProtocolVersion {
		conn.Close()
		t.Fatalf("unexpected ack: %s %v", ackRaw, err)
	}
	conn.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !app.remoteDeviceConnected() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := wsTestDial(base+"/connector/ws", token); err == nil {
		t.Fatal("reconnecting with already-used token after disconnect must be rejected")
	}
}

func TestConnectorTunnelRejectsProtocolVersionMismatch(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }
	sid, code, _, _ := app.connector.CreateSession(time.Now())
	_, token, _ := app.connector.ExchangeCode(code, time.Now())

	srv := httptest.NewServer(http.HandlerFunc(app.handleConnectorWS))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, _, err := wsTestDial(base+"/connector/ws", token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	tunnel := &testTunnel{ws: conn}
	claimBody, _ := json.Marshal(connector.ClaimPayload{SessionID: sid, ProtocolVersion: 99})
	if err := tunnel.writeAppFrame(connector.FrameClaim, claimBody); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	ft, ackRaw, err := tunnel.readAppFrame()
	if err != nil || ft != connector.FramePong {
		t.Fatalf("expected protocol mismatch ack frame, got ft=%#x err=%v", ft, err)
	}
	var ack connector.ClaimAckPayload
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.OK || !strings.Contains(ack.Error, "incompatible") {
		t.Fatalf("unexpected mismatch ack: %s", ackRaw)
	}
	view, ok := app.connector.GetSession(sid, time.Now())
	if !ok || view.State != connector.StateFailed || view.ErrorCode != i18n.ConnectorProtocolMismatch {
		t.Fatalf("expected failed protocol_mismatch session, got %+v", view)
	}
}

func TestConnectorSingleStreamWriteFailureDoesNotKillTunnel(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }
	app.connectorHeartbeatInterval = 50 * time.Millisecond

	sid, code, _, _ := app.connector.CreateSession(time.Now())
	_, token, _ := app.connector.ExchangeCode(code, time.Now())

	srv := httptest.NewServer(http.HandlerFunc(app.handleConnectorWS))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, _, err := wsTestDial(base+"/connector/ws", token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()
	tunnel := &testTunnel{ws: conn}
	claimBody, _ := json.Marshal(connector.ClaimPayload{SessionID: sid, ProtocolVersion: connector.ProtocolVersion})
	if err := tunnel.writeAppFrame(connector.FrameClaim, claimBody); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := tunnel.readAppFrame(); err != nil {
		t.Fatalf("claim ack: %v", err)
	}

	var local net.Conn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		local, err = net.DialTimeout("unix", app.remoteBridgeSocketPath(), 200*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if local == nil {
		t.Fatalf("bridge socket never ready: %v", err)
	}

	var streamID uint32
	for {
		ft, body, err := tunnel.readAppFrame()
		if err != nil {
			t.Fatalf("wait open: %v", err)
		}
		if ft == connector.FrameMuxOpen {
			streamID, _, _ = connector.SplitStreamBody(body)
			break
		}
	}
	_ = local.Close()

	if err := tunnel.writeAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(streamID, []byte("late-bytes"))); err != nil {
		t.Fatal(err)
	}
	if err := tunnel.writeAppFrame(connector.FramePing, []byte("still-alive")); err != nil {
		t.Fatal(err)
	}
	for {
		ft, body, err := tunnel.readAppFrame()
		if err != nil {
			t.Fatalf("tunnel died after single stream close: %v", err)
		}
		if ft == connector.FramePong && string(body) == "still-alive" {
			return
		}
	}
}

func TestConnectorTunnelClosesOnSilentPeer(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }
	app.connectorHeartbeatInterval = 30 * time.Millisecond

	sid, code, _, _ := app.connector.CreateSession(time.Now())
	_, token, _ := app.connector.ExchangeCode(code, time.Now())

	srv := httptest.NewServer(http.HandlerFunc(app.handleConnectorWS))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, _, err := wsTestDial(base+"/connector/ws", token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()
	tunnel := &testTunnel{ws: conn}
	claimBody, _ := json.Marshal(connector.ClaimPayload{SessionID: sid, ProtocolVersion: connector.ProtocolVersion})
	if err := tunnel.writeAppFrame(connector.FrameClaim, claimBody); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := tunnel.readAppFrame(); err != nil {
		t.Fatalf("claim ack: %v", err)
	}

	// 客户端保持静默不回 Pong，服务端应在约 3x heartbeat 后自动断开并释放槽位。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !app.remoteDeviceConnected() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("silent peer tunnel was not closed by server read timeout")
}

func TestConnectorWSRejectsUnsupportedWebSocketVersion(t *testing.T) {
	app := newConnectorTestApplication(t)
	srv := httptest.NewServer(http.HandlerFunc(app.handleConnectorWS))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/connector/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "8")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired || resp.Header.Get("Sec-WebSocket-Version") != "13" {
		t.Fatalf("got status=%d version=%q, want 426 + 13", resp.StatusCode, resp.Header.Get("Sec-WebSocket-Version"))
	}
}

func TestConnectorClaimPopulatesActiveTunnelAndDisconnectEndpoint(t *testing.T) {
	app := newConnectorTestApplication(t)
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) { return nil, nil }

	sid, code, _, err := app.connector.CreateSession(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.connector.ExchangeCode(code, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/connector/ws", app.handleConnectorWS)
	mux.HandleFunc("/api/connector/disconnect", app.handleConnectorDisconnect)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, _, err := wsTestDial(base+"/connector/ws", token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	tunnel := &testTunnel{ws: conn}
	claimBody, _ := json.Marshal(connector.ClaimPayload{
		SessionID:       sid,
		ProtocolVersion: connector.ProtocolVersion,
		Hostname:        "WIN-BOX",
		OS:              "windows",
		Arch:            "amd64",
		Version:         "v1.5.7",
	})
	if err := tunnel.writeAppFrame(connector.FrameClaim, claimBody); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := tunnel.readAppFrame(); err != nil {
		t.Fatalf("claim ack: %v", err)
	}

	app.mu.Lock()
	app.devices["REMOTE-DEV-1"] = &device{
		UDID: "REMOTE-DEV-1", Name: "Test iPhone", Connection: connectTypeUSB, IsOnline: true, remoteConnection: true,
	}
	app.mu.Unlock()

	snap := app.buildStatusSnapshot()
	if len(snap.ActiveConnectors) != 1 {
		t.Fatalf("expected 1 active connector, got %+v", snap.ActiveConnectors)
	}
	got := snap.ActiveConnectors[0]
	if got.Hostname != "WIN-BOX" || got.OS != "windows" || got.Arch != "amd64" || got.Version != "v1.5.7" || got.DeviceCount != 1 || len(got.Devices) != 1 || got.Devices[0] != "Test iPhone" {
		t.Fatalf("unexpected active connector view: %+v", got)
	}

	// 通过断开端点主动关闭在线隧道。
	req := httptest.NewRequest(http.MethodPost, "/api/connector/disconnect", nil)
	req.Header.Set("X-IOSBK-CSRF", app.csrfManager.Token())
	rec := httptest.NewRecorder()
	app.handleConnectorDisconnect(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disconnect status=%d body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(app.buildStatusSnapshot().ActiveConnectors) == 0 && !app.remoteDeviceConnected() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("active connector was not cleared after disconnect")
}

type testWSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

type testTunnel struct {
	ws *testWSConn
}

func wsTestDial(rawURL, bearerToken string) (*testWSConn, http.Header, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(rawURL, "ws://"), "wss://")
	host := trimmed
	path := "/"
	if i := strings.Index(trimmed, "/"); i >= 0 {
		host = trimmed[:i]
		path = trimmed[i:]
	}
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		return nil, nil, err
	}
	keyRaw := make([]byte, 16)
	if _, err := rand.Read(keyRaw); err != nil {
		conn.Close()
		return nil, nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw)
	req := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n"
	if bearerToken != "" {
		req += "Authorization: Bearer " + bearerToken + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, resp.Header, fmt.Errorf("upgrade rejected: HTTP %d", resp.StatusCode)
	}
	return &testWSConn{conn: conn, br: br}, resp.Header, nil
}

func (c *testWSConn) Close() error                      { return c.conn.Close() }
func (c *testWSConn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

func (c *testWSConn) readMessage() (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(c.br, head[:]); err != nil {
		return 0, nil, err
	}
	opcode := head[0] & 0x0F
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return opcode, payload, nil
}

func (c *testWSConn) writeMessage(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	head := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, 0x80|byte(n))
	case n < 65536:
		head = append(head, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		head = append(head, 0x80|127)
		head = append(head, ext[:]...)
	}
	head = append(head, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(head); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func (t *testTunnel) writeAppFrame(ft byte, body []byte) error {
	return t.ws.writeMessage(0x2, connector.EncodeAppFrame(ft, body))
}

func (t *testTunnel) readAppFrame() (byte, []byte, error) {
	for {
		opcode, payload, err := t.ws.readMessage()
		if err != nil {
			return 0, nil, err
		}
		if opcode == 0x8 {
			return 0, nil, fmt.Errorf("closed")
		}
		ft, body, err := connector.ParseAppFrame(payload)
		if err != nil {
			return 0, nil, err
		}
		if ft == connector.FramePing {
			_ = t.writeAppFrame(connector.FramePong, body)
			continue
		}
		return ft, body, nil
	}
}
