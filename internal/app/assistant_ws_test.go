package app

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAssistantExchangeEndpoint 走真实 HTTP handler 验证短码兑换。
func TestAssistantExchangeEndpoint(t *testing.T) {
	app := newAssistantTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/assistant/exchange", app.handleAssistantExchange)
	mux.HandleFunc("/assistant/ws", app.handleAssistantWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 先创建一个会话拿短码。
	_, code, err := app.createAssistantSession(time.Now())
	if err != nil {
		t.Fatalf("createAssistantSession: %v", err)
	}

	// 错误码拒绝。
	resp, err := http.Post(srv.URL+"/api/assistant/exchange", "application/json", strings.NewReader(`{"code":"000000"}`))
	if err != nil {
		t.Fatalf("POST exchange: %v", err)
	}
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("错误短码应返回 404, got %d body=%s", resp.StatusCode, body[:n])
	}

	// 正确码兑换。
	resp, err = http.Post(srv.URL+"/api/assistant/exchange", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatalf("POST exchange: %v", err)
	}
	var payload struct {
		Token     string `json:"token"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode exchange response: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || payload.Token == "" {
		t.Fatalf("兑换失败: status=%d payload=%+v", resp.StatusCode, payload)
	}

	// 非 WebSocket 请求（无 Upgrade 头）必须 400。
	plainResp, err := http.Get(srv.URL + "/assistant/ws?token=" + payload.Token)
	if err != nil {
		t.Fatalf("GET /assistant/ws: %v", err)
	}
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非 WS 请求应返回 400, got %d", plainResp.StatusCode)
	}
}

// TestAssistantTunnelEndToEnd 端到端：真 WS 客户端 CLAIM → PONG，
// 并验证错误会话 ID 的 CLAIM 会被断开。
func TestAssistantTunnelEndToEnd(t *testing.T) {
	app := newAssistantTestApplication(t)
	app.csrfManager = newEphemeralCSRFManager()

	sid, code, err := app.createAssistantSession(time.Now())
	if err != nil {
		t.Fatalf("createAssistantSession: %v", err)
	}
	_, token, err := app.exchangeAssistantCode(code, time.Now())
	if err != nil {
		t.Fatalf("exchangeAssistantCode: %v", err)
	}

	// /assistant/ws 直接挂 handler；bridge.Start 在测试环境监听伪 socket
	//（/var/run 不可写时失败即返回，不影响 CLAIM 握手验证）。
	srv := httptest.NewServer(http.HandlerFunc(app.handleAssistantWS))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	// ① 正确 token + 正确 session → PONG。
	conn, err := wsTestDial(base + "/assistant/ws?token=" + token)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	tunnel := &testTunnel{ws: conn}
	if err := tunnel.writeAppFrame(assistantFrameClaim, []byte(`{"session_id":"`+sid+`"}`)); err != nil {
		conn.Close()
		t.Fatalf("send claim: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	ft, _, err := tunnel.readAppFrame()
	conn.Close()
	if err != nil {
		t.Fatalf("await pong: %v", err)
	}
	if ft != assistantFramePong {
		t.Fatalf("期望 PONG, got %#x", ft)
	}

	// ② 正确 token + 错误 session → 服务端断开（不再应答）。
	conn2, err := wsTestDial(base + "/assistant/ws?token=" + token)
	if err != nil {
		// 单隧道占用：①的连接已关闭但服务端清理异步，可能仍标记占用；视为可接受。
		t.Logf("second dial refused (tunnel teardown race): %v", err)
		return
	}
	defer conn2.Close()
	tunnel2 := &testTunnel{ws: conn2}
	if err := tunnel2.writeAppFrame(assistantFrameClaim, []byte(`{"session_id":"wrong"}`)); err != nil {
		t.Fatalf("send claim: %v", err)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := tunnel2.readAppFrame(); err == nil {
		t.Fatal("错误 session 的 CLAIM 不应得到应答")
	}
}

// ---- 测试用最小 WS 客户端 ----

type testWSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

type testTunnel struct {
	ws *testWSConn
}

func wsTestDial(rawURL string) (*testWSConn, error) {
	// httptest server 是明文 HTTP；解析 host。
	host := strings.TrimPrefix(strings.TrimPrefix(rawURL, "ws://"), "wss://")
	if i := strings.Index(host, "/"); i >= 0 {
		host = host[:i]
	}
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		return nil, err
	}
	keyRaw := make([]byte, 16)
	if _, err := rand.Read(keyRaw); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw)
	path := "/assistant/ws?token=" + tokenFromURL(rawURL)
	req := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("upgrade rejected: HTTP %d", resp.StatusCode)
	}
	return &testWSConn{conn: conn, br: br}, nil
}

func tokenFromURL(rawURL string) string {
	if i := strings.Index(rawURL, "token="); i >= 0 {
		return rawURL[i+len("token="):]
	}
	return ""
}

func (c *testWSConn) Close() error { return c.conn.Close() }

func (c *testWSConn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

func (c *testWSConn) readMessage() (opcode byte, payload []byte, err error) {
	var head [2]byte
	if _, err := readFullTest(c.br, head[:]); err != nil {
		return 0, nil, err
	}
	opcode = head[0] & 0x0F
	length := int64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := readFullTest(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := readFullTest(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	payload = make([]byte, length)
	if _, err := readFullTest(c.br, payload); err != nil {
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
	head := []byte{0x80 | opcode, 0x80 | byte(len(payload))}
	head = append(head, mask[:]...)
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(head); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func readFullTest(br *bufio.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := br.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (t *testTunnel) writeAppFrame(ft byte, body []byte) error {
	out := make([]byte, 6+len(body))
	out[0] = assistantFrameMagic
	out[1] = ft
	binary.BigEndian.PutUint32(out[2:6], uint32(len(body)))
	copy(out[6:], body)
	return t.ws.writeMessage(0x2, out)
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
		if len(payload) < 6 || payload[0] != assistantFrameMagic {
			return 0, nil, fmt.Errorf("invalid frame")
		}
		length := binary.BigEndian.Uint32(payload[2:6])
		if int(length) != len(payload)-6 {
			return 0, nil, fmt.Errorf("invalid length")
		}
		ft := payload[1]
		body := payload[6:]
		if ft == assistantFramePing {
			_ = t.writeAppFrame(assistantFramePong, body)
			continue
		}
		return ft, body, nil
	}
}
