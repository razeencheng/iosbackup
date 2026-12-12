package connector

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestWSConn(rw net.Conn, br io.Reader) *WSConn {
	return &WSConn{rw: rw, br: br}
}

func makeMinimalBinaryPlistDict() []byte {
	// bplist00 + 3 对象（顶层 1 对键值 dict、key "HostID"、val "ABC"）+ 偏移表 + 32 字节尾部。
	var b bytes.Buffer
	b.WriteString("bplist00")
	off0 := byte(b.Len())
	b.Write([]byte{0xD1, 0x01, 0x02})
	off1 := byte(b.Len())
	b.Write([]byte{0x56, 'H', 'o', 's', 't', 'I', 'D'})
	off2 := byte(b.Len())
	b.Write([]byte{0x53, 'A', 'B', 'C'})
	offTable := uint64(b.Len())
	b.Write([]byte{off0, off1, off2})
	var trailer [32]byte
	trailer[6] = 1 // offsetIntSize
	trailer[7] = 1 // objectRefSize
	binary.BigEndian.PutUint64(trailer[8:16], 3)
	binary.BigEndian.PutUint64(trailer[16:24], 0)
	binary.BigEndian.PutUint64(trailer[24:32], offTable)
	b.Write(trailer[:])
	return b.Bytes()
}

func TestWSReadMessageRejects64BitOverflowWithoutPanic(t *testing.T) {
	raw := []byte{0x82, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = right.Read(buf)
	}()
	c := newTestWSConn(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for 64-bit overflow length")
	}
}

func TestWSReadMessageRejectsUnmaskedClientFrame(t *testing.T) {
	raw := []byte{0x82, 0x03, 'a', 'b', 'c'}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	closed := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 256)
		n, _ := right.Read(buf)
		closed <- buf[:n]
	}()
	c := newTestWSConn(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for unmasked client frame")
	}
	frame := <-closed
	if len(frame) < 4 || frame[0] != 0x88 || binary.BigEndian.Uint16(frame[2:4]) != wsCloseProtocolError {
		t.Fatalf("expected 1002 close frame, got %x", frame)
	}
}

func TestWSReadMessageRejectsFragmentedFrame(t *testing.T) {
	raw := []byte{0x02, 0x80, 0x01, 0x02, 0x03, 0x04}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = right.Read(buf)
	}()
	c := newTestWSConn(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for fragmented frame")
	}
}

func TestWSReadMessageRejectsOversizedControlFrame(t *testing.T) {
	raw := []byte{0x89, 0xFE, 0x00, 0x7E, 0x01, 0x02, 0x03, 0x04}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = right.Read(buf)
	}()
	c := newTestWSConn(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for control frame > 125 bytes")
	}
}

func TestWSReadTimeoutExpiresOnSilentPeer(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()

	c := newTestWSConn(left, left)
	c.SetReadTimeout(40 * time.Millisecond)
	start := time.Now()
	_, _, err := c.ReadMessage()
	if err == nil {
		t.Fatal("expected read timeout error on silent peer")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("read timeout took too long: %v", time.Since(start))
	}
}

func TestValidateUpgradeRequestChecksMethodVersionKeyAndConnection(t *testing.T) {
	baseReq := func(method string) *http.Request {
		req := httptest.NewRequest(method, "/connector/ws", nil)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "keep-alive, Upgrade")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		return req
	}

	if status, err := ValidateUpgradeRequest(baseReq(http.MethodPost)); err == nil || status != http.StatusMethodNotAllowed {
		t.Fatalf("POST upgrade got status=%d err=%v, want 405", status, err)
	}

	reqNoUpgrade := baseReq(http.MethodGet)
	reqNoUpgrade.Header.Set("Connection", "keep-alive")
	if status, err := ValidateUpgradeRequest(reqNoUpgrade); err == nil || status != http.StatusBadRequest {
		t.Fatalf("missing Connection: Upgrade got status=%d err=%v, want 400", status, err)
	}

	reqNoVer := baseReq(http.MethodGet)
	reqNoVer.Header.Del("Sec-WebSocket-Version")
	if status, err := ValidateUpgradeRequest(reqNoVer); err == nil || status != http.StatusBadRequest {
		t.Fatalf("missing Sec-WebSocket-Version got status=%d err=%v, want 400", status, err)
	}

	reqWrongVer := baseReq(http.MethodGet)
	reqWrongVer.Header.Set("Sec-WebSocket-Version", "8")
	if status, err := ValidateUpgradeRequest(reqWrongVer); err == nil || status != http.StatusUpgradeRequired {
		t.Fatalf("wrong Sec-WebSocket-Version got status=%d err=%v, want 426", status, err)
	}

	reqBadKey := baseReq(http.MethodGet)
	reqBadKey.Header.Set("Sec-WebSocket-Key", "c2hvcnQ=") // 5 bytes, not 16
	if status, err := ValidateUpgradeRequest(reqBadKey); err == nil || status != http.StatusBadRequest {
		t.Fatalf("short Sec-WebSocket-Key got status=%d err=%v, want 400", status, err)
	}

	if status, err := ValidateUpgradeRequest(baseReq(http.MethodGet)); err != nil || status != 0 {
		t.Fatalf("valid upgrade rejected: status=%d err=%v", status, err)
	}
}

func TestValidatePairRecordGuards(t *testing.T) {
	validXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>HostID</key>
	<string>ABC</string>
	<key>EscrowBag</key>
	<data>AQID</data>
	<key>Enabled</key>
	<true/>
</dict>
</plist>`)
	validBinary := makeMinimalBinaryPlistDict()

	if err := ValidatePairRecord("TEST-UDID-0001", validXML); err != nil {
		t.Fatalf("valid XML plist rejected: %v", err)
	}
	if err := ValidatePairRecord("TEST-UDID-0001", validBinary); err != nil {
		t.Fatalf("valid binary plist rejected: %v", err)
	}
	for _, badUDID := range []string{"SystemConfiguration", "systemconfiguration", "../etc/passwd", ""} {
		if err := ValidatePairRecord(badUDID, validXML); err == nil {
			t.Fatalf("disallowed udid %q was accepted", badUDID)
		}
	}
	invalidPayloads := [][]byte{
		[]byte("not a plist"),
		[]byte(`<plist><dict></dict></plist>`),
		[]byte(`<plist><dict><key>HostID</key></dict></plist>`),
		[]byte(`<plist><dict><string>missing-key</string></dict></plist>`),
		[]byte(`<plist><dict><key>A</key><string>1</string></dict><extra/></plist>`),
		[]byte(`<plist><dict><key>A</key><string>1</string></plist>`),
		append([]byte("bplist00"), make([]byte, 32)...), // 假 bplist 尾部全 0
		append([]byte("bplist00"), bytes.Repeat([]byte{0xFF}, 48)...),
	}
	for i, bad := range invalidPayloads {
		if err := ValidatePairRecord("AAAA1111", bad); err == nil {
			t.Fatalf("invalid payload #%d was accepted: %q", i, string(bad))
		}
	}
	oversized := bytes.Repeat([]byte("a"), MaxPairRecordLen+1)
	if err := ValidatePairRecord("AAAA1111", oversized); err == nil {
		t.Fatal("oversized payload was accepted")
	}
}

func TestManagerTokenSingleUseExpiryAndTerminalRejection(t *testing.T) {
	m := NewManager()
	now := time.Now().UTC()
	sid, code, exp, err := m.CreateSession(now)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(code) != CodeLength || strings.Trim(code, CodeAlphabet) != "" {
		t.Fatalf("unexpected code format: %q", code)
	}
	if view, ok := m.GetSession(sid, now); !ok || view.ExpiresAt != exp.Format(time.RFC3339) {
		t.Fatalf("GetSession missing expires_at: ok=%v view=%+v", ok, view)
	}

	// 过期未使用的配对码应返回 ErrSessionExpired 而非 ErrSessionNotFound。
	_, expiredCode, _, err := m.CreateSession(now.Add(-SessionTTL - time.Second))
	if err != nil {
		t.Fatalf("CreateSession #2: %v", err)
	}
	if _, _, err := m.ExchangeCode(expiredCode, now); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expired code got %v, want ErrSessionExpired", err)
	}

	gotSID, token, err := m.ExchangeCode(code, now)
	if err != nil || gotSID != sid || token == "" {
		t.Fatalf("ExchangeCode: sid=%q tokenLen=%d err=%v", gotSID, len(token), err)
	}
	if _, err := m.ReserveTunnel("wrong-token", now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("wrong token got %v, want ErrTokenInvalid", err)
	}
	reservedSID, err := m.ReserveTunnel(token, now)
	if err != nil || reservedSID != sid {
		t.Fatalf("ReserveTunnel: sid=%q err=%v", reservedSID, err)
	}
	// 活跃长隧道超过 SessionTTL 后，重放其配对码应返回 ErrSessionConsumed，且不得删除活跃会话。
	if _, _, err := m.ExchangeCode(code, now.Add(SessionTTL+time.Minute)); !errors.Is(err, ErrSessionConsumed) {
		t.Fatalf("late replay of active session code got %v, want ErrSessionConsumed", err)
	}
	if _, ok := m.GetSession(sid, now.Add(SessionTTL+time.Minute)); !ok {
		t.Fatal("active tunnel session was pruned on late code replay")
	}

	m.DetachTunnel(sid, "api.connector_disconnected", "")
	if _, err := m.ReserveTunnel(token, now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("replay after detach got %v, want ErrTokenInvalid", err)
	}
}

func TestManagerTwoPhaseDetachHoldsSlotUntilFinished(t *testing.T) {
	m := NewManager()
	now := time.Now().UTC()
	sid1, code1, _, _ := m.CreateSession(now)
	_, tok1, err := m.ExchangeCode(code1, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReserveTunnel(tok1, now); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	bridge := NewBridge(filepath.Join(t.TempDir(), "s"))
	if err := m.AttachTunnel(sid1, newTestWSConn(left, left), bridge); err != nil {
		t.Fatal(err)
	}

	_, code2, _, _ := m.CreateSession(now)
	_, tok2, err := m.ExchangeCode(code2, now)
	if err != nil {
		t.Fatal(err)
	}

	detached := m.BeginDetachTunnel(sid1, "api.connector_disconnected", "")
	if detached != bridge {
		t.Fatalf("BeginDetachTunnel returned wrong bridge")
	}
	if m.HasBridge() {
		t.Fatal("HasBridge should be false immediately after BeginDetachTunnel")
	}
	if _, err := m.ReserveTunnel(tok2, now); !errors.Is(err, ErrTunnelBusy) {
		t.Fatalf("second tunnel reserved before FinishDetachTunnel: err=%v, want ErrTunnelBusy", err)
	}

	m.FinishDetachTunnel(sid1)
	if _, err := m.ReserveTunnel(tok2, now); err != nil {
		t.Fatalf("second tunnel should succeed after FinishDetachTunnel: %v", err)
	}
}

func TestManagerFailActiveTunnelReturnsConnAndSkipsPaired(t *testing.T) {
	m := NewManager()
	now := time.Now().UTC()
	sid, code, _, _ := m.CreateSession(now)
	_, tok, _ := m.ExchangeCode(code, now)
	if _, err := m.ReserveTunnel(tok, now); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	ws := newTestWSConn(left, left)
	bridge := NewBridge(filepath.Join(t.TempDir(), "s"))
	if err := m.AttachTunnel(sid, ws, bridge); err != nil {
		t.Fatal(err)
	}

	gotWS, ok := m.FailActiveTunnel("api.trust_denied", "user denied")
	if !ok || gotWS != ws {
		t.Fatalf("expected FailActiveTunnel to return active ws, ok=%v ws=%v", ok, gotWS)
	}
	// 随后断连清理时，不能用通用断开错误覆盖具体的配对失败错误码。
	m.DetachTunnel(sid, "api.connector_disconnected", "")
	view, _ := m.GetSession(sid, now)
	if view.State != StateFailed || view.ErrorCode != "api.trust_denied" {
		t.Fatalf("expected preserved api.trust_denied after detach, got %+v", view)
	}

	// 已配对成功的隧道不应因第二台设备失败而被关闭。
	sid2, code2, _, _ := m.CreateSession(now)
	_, tok2, _ := m.ExchangeCode(code2, now)
	if _, err := m.ReserveTunnel(tok2, now); err != nil {
		t.Fatal(err)
	}
	if err := m.AttachTunnel(sid2, ws, bridge); err != nil {
		t.Fatal(err)
	}
	if !m.MarkPaired("UDID-PAIRED") {
		t.Fatal("expected MarkPaired to succeed")
	}
	if gotWS2, ok2 := m.FailActiveTunnel("api.pair_failed", ""); ok2 || gotWS2 != nil {
		t.Fatalf("paired tunnel must not be failed/closed, ok=%v ws=%v", ok2, gotWS2)
	}
}

func TestManagerActiveTunnelInfoAndDisconnect(t *testing.T) {
	m := NewManager()
	now := time.Now().UTC()
	if m.ActiveTunnel() != nil {
		t.Fatal("expected nil ActiveTunnel before attach")
	}
	sid, code, _, _ := m.CreateSession(now)
	_, tok, _ := m.ExchangeCode(code, now)
	if _, err := m.ReserveTunnel(tok, now); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	ws := newTestWSConn(left, left)
	bridge := NewBridge(filepath.Join(t.TempDir(), "s"))
	if err := m.AttachTunnel(sid, ws, bridge); err != nil {
		t.Fatal(err)
	}

	m.SetTunnelInfo(sid, TunnelInfo{
		Hostname:    "WIN-TEST\r\n",
		OS:          "windows",
		Arch:        "amd64",
		Version:     "v1.5.7",
		RemoteAddr:  "192.0.2.10",
		ConnectedAt: now.Format(time.RFC3339),
	})
	info := m.ActiveTunnel()
	if info == nil || info.Hostname != "WIN-TEST" || info.OS != "windows" || info.RemoteAddr != "192.0.2.10" {
		t.Fatalf("unexpected ActiveTunnel: %+v", info)
	}
	gotWS, ok := m.DisconnectActiveTunnel()
	if !ok || gotWS != ws {
		t.Fatalf("DisconnectActiveTunnel got ok=%v ws=%v", ok, gotWS)
	}
	m.DetachTunnel(sid, "api.connector_disconnected", "")
	if m.ActiveTunnel() != nil {
		t.Fatalf("expected nil ActiveTunnel after detach, got %+v", m.ActiveTunnel())
	}
}

func TestManagerPairRecordStateMachine(t *testing.T) {
	m := NewManager()
	now := time.Now()
	sid, code, _, _ := m.CreateSession(now)
	_, tok, _ := m.ExchangeCode(code, now)
	if _, err := m.ReserveTunnel(tok, now); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	bridge := NewBridge(filepath.Join(t.TempDir(), "s"))
	if err := m.AttachTunnel(sid, newTestWSConn(left, left), bridge); err != nil {
		t.Fatal(err)
	}

	req, ws := m.BeginPairRecordRequest([]string{"UDID-1"})
	if len(req) != 1 || ws == nil {
		t.Fatalf("expected request for UDID-1, got %v", req)
	}
	m.MarkPairRecordRetryable([]string{"UDID-1"})
	if _, ok := m.MatchRequestedPairRecord("UDID-1"); ok {
		t.Fatal("retryable udid should not remain pending")
	}
	req2, _ := m.BeginPairRecordRequest([]string{"UDID-1"})
	if len(req2) != 1 {
		t.Fatalf("expected retry request after transient missing, got %v", req2)
	}
	if canonical, ok := m.MatchRequestedPairRecord("udid-1"); !ok || canonical != "UDID-1" {
		t.Fatalf("case-insensitive match failed: %q %v", canonical, ok)
	}
	m.MarkPairRecordInstalled("UDID-1")
	if req3, _ := m.BeginPairRecordRequest([]string{"UDID-1"}); len(req3) != 0 {
		t.Fatalf("installed udid should not be re-requested: %v", req3)
	}
}

func TestBridgeStreamsOrderAndCleanShutdown(t *testing.T) {
	dir, err := os.MkdirTemp("", "bk-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	// macOS 的 sockaddr_un.sun_path 上限为 104 字节，过长时退回 /tmp 短路径。
	socket := filepath.Join(dir, "s")
	if len(socket) > 96 {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "bk-")
		if err != nil {
			t.Fatalf("MkdirTemp(/tmp): %v", err)
		}
		socket = filepath.Join(dir, "s")
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bridge := NewBridge(socket)
	if err := bridge.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	client, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// 连续写入并立刻半关闭/关闭，验证同一流的 OPEN -> DATA -> CLOSE 严格保序且不丢 CLOSE。
	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	var streamID uint32
	select {
	case msg := <-bridge.Outbound():
		if msg.Type != BridgeMsgOpen {
			t.Fatalf("expected BridgeMsgOpen first, got %v", msg.Type)
		}
		streamID = msg.StreamID
	case <-time.After(3 * time.Second):
		t.Fatal("missing open message")
	}

	select {
	case msg := <-bridge.Outbound():
		if msg.Type != BridgeMsgData || msg.StreamID != streamID || string(msg.Data) != "hello" {
			t.Fatalf("unexpected data message: %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing upstream chunk")
	}

	if !bridge.WriteData(streamID, []byte("world")) {
		t.Fatal("WriteData failed")
	}
	buf := make([]byte, 32)
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := client.Read(buf)
	if err != nil || string(buf[:n]) != "world" {
		t.Fatalf("downstream mismatch: %q %v", buf[:n], err)
	}

	_ = client.Close()
	select {
	case msg := <-bridge.Outbound():
		if msg.Type != BridgeMsgClose || msg.StreamID != streamID {
			t.Fatalf("expected BridgeMsgClose for stream %d, got %+v", streamID, msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing close message")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = bridge.Close()
	}()
	_ = bridge.Close()
	wg.Wait()
	select {
	case <-bridge.Done():
	default:
		t.Fatal("bridge.Done not closed")
	}
}

func TestCreateSessionExcludesTerminalSessionsFromLimit(t *testing.T) {
	m := NewManager()
	base := time.Now()
	// 连续创建并结束 20 个终态会话，不得触发 MaxActiveSessions(8) 的 409 上限。
	for i := 0; i < 20; i++ {
		now := base.Add(time.Duration(i) * time.Second)
		sid, _, _, err := m.CreateSession(now)
		if err != nil {
			t.Fatalf("CreateSession #%d unexpectedly failed after terminal sessions: %v", i+1, err)
		}
		m.SetSessionFailed(sid, "api.connector_disconnected", "")
	}
	// 但同时存在 8 个未结束（waiting）会话时，第 9 个仍须被限制。
	for i := 0; i < MaxActiveSessions; i++ {
		if _, _, _, err := m.CreateSession(base.Add(time.Duration(30+i) * time.Second)); err != nil {
			t.Fatalf("pending session #%d failed: %v", i+1, err)
		}
	}
	if _, _, _, err := m.CreateSession(base.Add(60 * time.Second)); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("expected ErrTooManySessions on 9th pending session, got %v", err)
	}
}

func TestSessionViewCodeUsedAndSnapshotPrefersActiveTunnel(t *testing.T) {
	m := NewManager()
	t0 := time.Now()
	sidA, codeA, _, err := m.CreateSession(t0)
	if err != nil {
		t.Fatal(err)
	}
	viewA, ok := m.GetSession(sidA, t0)
	if !ok || viewA.CodeUsed {
		t.Fatalf("new waiting session must have code_used=false: %+v", viewA)
	}
	_, tokenA, err := m.ExchangeCode(codeA, t0.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	viewA, ok = m.GetSession(sidA, t0.Add(time.Second))
	if !ok || !viewA.CodeUsed {
		t.Fatalf("exchanged waiting session must report code_used=true: %+v", viewA)
	}

	// 另一标签页随后新建更晚的 waiting 会话 B；A 建立隧道后 Snapshot 必须优先返回活跃隧道会话 A。
	sidB, _, _, err := m.CreateSession(t0.Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snap := m.Snapshot(t0.Add(2 * time.Second)); snap == nil || snap.SessionID != sidB {
		t.Fatalf("without active tunnel expected newest session B, got %+v", snap)
	}
	if _, err := m.ReserveTunnel(tokenA, t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if err := m.AttachTunnel(sidA, newTestWSConn(c1, c1), NewBridge(filepath.Join(t.TempDir(), "s"))); err != nil {
		t.Fatal(err)
	}
	if snap := m.Snapshot(t0.Add(3 * time.Second)); snap == nil || snap.SessionID != sidA || snap.State != StateConnected {
		t.Fatalf("active tunnel session A must not be shadowed by waiting session B, got %+v", snap)
	}

	// ClearSessionWarning 仅清除匹配 code 的告警。
	m.SetSessionWarning("api.connector_pair_record_save_failed", "disk full")
	if m.ClearSessionWarning("api.other_warning") {
		t.Fatal("mismatched warning code must not clear active warning")
	}
	if !m.ClearSessionWarning("api.connector_pair_record_save_failed") {
		t.Fatal("matching warning code should clear active warning")
	}
	viewA, _ = m.GetSession(sidA, t0.Add(4*time.Second))
	if viewA.WarningCode != "" || viewA.WarningDetail != "" {
		t.Fatalf("warning not cleared: %+v", viewA)
	}
}
