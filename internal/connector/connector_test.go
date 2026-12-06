package connector

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWSReadMessageRejects64BitOverflowWithoutPanic(t *testing.T) {
	// Masked frame with 64-bit length 0xFFFFFFFFFFFFFFFF (MSB set) used to turn
	// negative under int64 conversion and panic in make([]byte, length).
	raw := []byte{0x82, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = right.Read(buf)
	}()
	c := NewWSConnForTest(left, bytes.NewReader(raw))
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
	c := NewWSConnForTest(left, bytes.NewReader(raw))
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
	c := NewWSConnForTest(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for fragmented frame")
	}
}

func TestWSReadMessageRejectsOversizedControlFrame(t *testing.T) {
	// Masked ping frame with extended 16-bit length 126 (> RFC 6455 125-byte limit).
	raw := []byte{0x89, 0xFE, 0x00, 0x7E, 0x01, 0x02, 0x03, 0x04}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = right.Read(buf)
	}()
	c := NewWSConnForTest(left, bytes.NewReader(raw))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error for control frame > 125 bytes")
	}
}

func TestValidateUpgradeRequestChecksMethodAndConnection(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/connector/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if status, err := ValidateUpgradeRequest(req); err == nil || status != http.StatusMethodNotAllowed {
		t.Fatalf("POST upgrade got status=%d err=%v, want 405", status, err)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/connector/ws", nil)
	req2.Header.Set("Upgrade", "websocket")
	req2.Header.Set("Connection", "keep-alive")
	req2.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if status, err := ValidateUpgradeRequest(req2); err == nil || status != http.StatusBadRequest {
		t.Fatalf("missing Connection: Upgrade got status=%d err=%v, want 400", status, err)
	}

	req3 := httptest.NewRequest(http.MethodGet, "/connector/ws", nil)
	req3.Header.Set("Upgrade", "websocket")
	req3.Header.Set("Connection", "keep-alive, Upgrade")
	req3.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if status, err := ValidateUpgradeRequest(req3); err != nil || status != 0 {
		t.Fatalf("valid upgrade rejected: status=%d err=%v", status, err)
	}
}

func TestValidatePairRecordGuards(t *testing.T) {
	validXML := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>HostID</key><string>ABC</string></dict></plist>`)
	validBinary := append([]byte("bplist00"), make([]byte, 32)...)

	if err := ValidatePairRecord("00008030-0011223344556677", validXML); err != nil {
		t.Fatalf("valid XML plist rejected: %v", err)
	}
	if err := ValidatePairRecord("00008030-0011223344556677", validBinary); err != nil {
		t.Fatalf("valid binary plist rejected: %v", err)
	}
	for _, badUDID := range []string{"SystemConfiguration", "systemconfiguration", "../etc/passwd", ""} {
		if err := ValidatePairRecord(badUDID, validXML); err == nil {
			t.Fatalf("disallowed udid %q was accepted", badUDID)
		}
	}
	if err := ValidatePairRecord("AAAA1111", []byte("not a plist")); err == nil {
		t.Fatal("non-plist payload was accepted")
	}
	oversized := bytes.Repeat([]byte("a"), MaxPairRecordLen+1)
	if err := ValidatePairRecord("AAAA1111", oversized); err == nil {
		t.Fatal("oversized payload was accepted")
	}
}

func TestManagerTokenSingleUseAndTerminalRejection(t *testing.T) {
	m := NewManager()
	now := time.Now()
	sid, code, _, err := m.CreateSession(now)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(code) != CodeLength || strings.Trim(code, CodeAlphabet) != "" {
		t.Fatalf("unexpected code format: %q", code)
	}
	gotSID, token, err := m.ExchangeCode(code, now, func(id string, _ time.Time) (string, error) {
		return "tok-" + id, nil
	})
	if err != nil || gotSID != sid {
		t.Fatalf("ExchangeCode: sid=%q err=%v", gotSID, err)
	}
	// Wrong token fails constant-time hash check.
	if err := m.ReserveTunnel(sid, "wrong-token", now); err != ErrTokenInvalid {
		t.Fatalf("wrong token got %v, want ErrTokenInvalid", err)
	}
	// Valid token reserves once.
	if err := m.ReserveTunnel(sid, token, now); err != nil {
		t.Fatalf("ReserveTunnel: %v", err)
	}
	// Detach marks terminal failed; reconnecting with same token must fail.
	m.DetachTunnel(sid, "api.connector_disconnected", "")
	if err := m.ReserveTunnel(sid, token, now); err != ErrTokenInvalid {
		t.Fatalf("replay after detach got %v, want ErrTokenInvalid", err)
	}
}

func TestManagerPairRecordStateMachine(t *testing.T) {
	m := NewManager()
	now := time.Now()
	sid, code, _, _ := m.CreateSession(now)
	_, tok, _ := m.ExchangeCode(code, now, func(id string, _ time.Time) (string, error) { return "t-" + id, nil })
	if err := m.ReserveTunnel(sid, tok, now); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	bridge := NewBridge(filepath.Join(t.TempDir(), "s"))
	if err := m.AttachTunnel(sid, NewWSConnForTest(left, left), bridge); err != nil {
		t.Fatal(err)
	}

	req, ws := m.BeginPairRecordRequest([]string{"UDID-1"})
	if len(req) != 1 || ws == nil {
		t.Fatalf("expected request for UDID-1, got %v", req)
	}
	// Retryable failure (device not trusted yet) unlocks retry later.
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

func TestBridgeStreamsAndCleanShutdown(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "usbmuxd-remote")
	bridge := NewBridge(socket)
	if err := bridge.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	client, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	var streamID uint32
	select {
	case ev := <-bridge.Events():
		if ev.Type != BridgeEventOpen {
			t.Fatalf("expected open, got %v", ev.Type)
		}
		streamID = ev.StreamID
	case <-time.After(3 * time.Second):
		t.Fatal("missing open event")
	}

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case chunk := <-bridge.DataOut():
		if chunk.StreamID != streamID || string(chunk.Data) != "hello" {
			t.Fatalf("unexpected chunk: %+v", chunk)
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

	// Concurrent snapshot/close safety under -race.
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
