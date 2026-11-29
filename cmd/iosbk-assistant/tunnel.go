package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 Sec-WebSocket-Accept 固定要求 SHA-1
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
)

// ---- 最小 WebSocket 客户端（RFC 6455 子集，标准库实现）----
//
// 与 NAS 侧服务端帧格式互补：客户端→服务端必须掩码，服务端→客户端不掩码。

type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

func defaultCtx() context.Context { return context.Background() }

// wsDial 建立 WS 连接（wss 走 TLS；skipVerify 用于自签名）。
func wsDial(rawURL string, skipVerify bool) (*wsClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	var conn net.Conn
	d := net.Dialer{Timeout: dialTimeout}
	switch u.Scheme {
	case "ws":
		conn, err = d.Dial("tcp", host)
	case "wss":
		conn, err = tls.DialWithDialer(&d, "tcp", host, &tls.Config{ServerName: hostOnly(host), InsecureSkipVerify: skipVerify}) //nolint:gosec // 用户显式 --insecure
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	keyRaw := make([]byte, 16)
	if _, err := rand.Read(keyRaw); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw)
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("upgrade rejected: HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != wsClientAccept(key) {
		conn.Close()
		return nil, fmt.Errorf("websocket accept mismatch")
	}
	return &wsClient{conn: conn, br: br}, nil
}

func wsClientAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func (c *wsClient) Close() error { return c.conn.Close() }

// readMessage 读一条完整消息（客户端侧服务端帧不掩码；容忍服务端 pong 插入）。
func (c *wsClient) readMessage() (opcode byte, payload []byte, err error) {
	for {
		var head [2]byte
		if _, err := io.ReadFull(c.br, head[:]); err != nil {
			return 0, nil, err
		}
		opcode := head[0] & 0x0F
		length := int64(head[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint64(ext[:]))
		}
		if length > frameMaxPayload {
			return 0, nil, fmt.Errorf("message too large")
		}
		// RFC 6455：服务端不得掩码，但读侧仍按掩码位解掩码，避免非标准对端把帧解析错位。
		var mask [4]byte
		masked := head[1]&0x80 != 0
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8:
			return 0x8, payload, nil
		case 0x9: // ping → pong
			if err := c.writeMessage(0xA, payload); err != nil {
				return 0, nil, err
			}
			continue
		case 0x1, 0x2:
			return opcode, payload, nil
		default:
			continue
		}
	}
}

// writeMessage 写一条消息（客户端帧必须掩码）。
func (c *wsClient) writeMessage(opcode byte, payload []byte) error {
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

// ---- 应用帧（与 NAS 侧一致）：WS 消息内 [magic][type][len:4B BE][payload] ----

type tunnelConn struct {
	ws *wsClient
}

func newTunnelConn(ws *wsClient) *tunnelConn { return &tunnelConn{ws: ws} }

func (t *tunnelConn) writeAppFrame(ft byte, body []byte) error {
	out := make([]byte, 6+len(body))
	out[0] = frameMagic
	out[1] = ft
	binary.BigEndian.PutUint32(out[2:6], uint32(len(body)))
	copy(out[6:], body)
	return t.ws.writeMessage(0x2, out)
}

func (t *tunnelConn) readAppFrame() (byte, []byte, error) {
	for {
		opcode, payload, err := t.ws.readMessage()
		if err != nil {
			return 0, nil, err
		}
		if opcode == 0x8 {
			return 0, nil, fmt.Errorf("server closed tunnel")
		}
		if len(payload) < 6 || payload[0] != frameMagic {
			return 0, nil, fmt.Errorf("invalid frame from server")
		}
		length := binary.BigEndian.Uint32(payload[2:6])
		if length > frameMaxPayload || int(length) != len(payload)-6 {
			return 0, nil, fmt.Errorf("invalid frame length")
		}
		ft := payload[1]
		body := payload[6:]
		if ft == framePing {
			_ = t.writeAppFrame(framePong, body)
			continue
		}
		return ft, body, nil
	}
}

// ---- 转发循环：streamID ↔ muxer 连接 ----

type muxStream struct {
	id    uint32
	conn  net.Conn
	t     *tunnelConn
	table *streamTable
}

// pump 主转发循环：
//   - NAS → 助手 MUX_DATA(streamID,data)：写入对应 muxer 连接（不存在则拨号）
//   - muxer 响应 → MUX_DATA 帧回传；连接 EOF → MUX_CLOSE
func (t *tunnelConn) pump(muxerAddr string) error {
	network, address := parseAddr(muxerAddr)
	streams := newStreamTable()

	type incoming struct {
		ft   byte
		body []byte
		err  error
	}
	frames := make(chan incoming, 32)
	go func() {
		for {
			ft, body, err := t.readAppFrame()
			frames <- incoming{ft, body, err}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case item := <-frames:
			if item.err != nil {
				streams.closeAll()
				return item.err
			}
			switch item.ft {
			case frameMuxData:
				id, data, ok := splitStream(item.body)
				if !ok {
					continue
				}
				// streamID 0 是控制通道（JSON 指令），不参与 muxer 流。
				if id == controlStreamID {
					t.handleControlMessage(data)
					continue
				}
				stream, err := streams.getOrCreate(id, network, address, t)
				if err != nil {
					// muxer 拨号失败：回 CLOSE 让 NAS 侧释放对应 idevice 连接。
					_ = t.writeAppFrame(frameMuxClose, streamIDBody(id))
					continue
				}
				if _, err := stream.conn.Write(data); err != nil {
					streams.remove(id)
					_ = t.writeAppFrame(frameMuxClose, streamIDBody(id))
				}
			case frameMuxClose:
				id, _, ok := splitStream(item.body)
				if ok && id != controlStreamID {
					streams.remove(id)
				}
			case frameMuxOpen:
				// bridge 通知为这条流拨号 muxer；随后该流的 MUX_DATA 直接写入。
				id, _, ok := splitStream(item.body)
				if !ok || id == controlStreamID {
					continue
				}
				if _, err := streams.getOrCreate(id, network, address, t); err != nil {
					_ = t.writeAppFrame(frameMuxClose, streamIDBody(id))
				}
			}
		}
	}
}

func splitStream(body []byte) (uint32, []byte, bool) {
	if len(body) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(body[:4]), body[4:], true
}

func streamIDBody(id uint32) []byte {
	body := make([]byte, 4)
	binary.BigEndian.PutUint32(body, id)
	return body
}

// streamTable 管理活动 muxer 连接；读端 goroutine 把 muxer 响应回传隧道。
type streamTable struct {
	mu      sync.Mutex
	streams map[uint32]*muxStream
}

func newStreamTable() *streamTable {
	return &streamTable{streams: make(map[uint32]*muxStream)}
}

func (s *streamTable) getOrCreate(id uint32, network, address string, t *tunnelConn) (*muxStream, error) {
	s.mu.Lock()
	if stream, ok := s.streams[id]; ok {
		s.mu.Unlock()
		return stream, nil
	}
	s.mu.Unlock()
	conn, err := net.DialTimeout(network, address, dialTimeout)
	if err != nil {
		return nil, err
	}
	stream := &muxStream{id: id, conn: conn, t: t, table: s}
	s.mu.Lock()
	// 双检：并发拨号时保留既有流，关闭多余的。
	if existing, ok := s.streams[id]; ok {
		s.mu.Unlock()
		conn.Close()
		return existing, nil
	}
	s.streams[id] = stream
	s.mu.Unlock()
	go stream.pumpOut()
	return stream, nil
}

func (s *streamTable) remove(id uint32) {
	s.mu.Lock()
	stream := s.streams[id]
	delete(s.streams, id)
	s.mu.Unlock()
	if stream != nil {
		_ = stream.conn.Close()
	}
}

func (s *streamTable) closeAll() {
	s.mu.Lock()
	streams := make([]*muxStream, 0, len(s.streams))
	for _, stream := range s.streams {
		streams = append(streams, stream)
	}
	s.streams = make(map[uint32]*muxStream)
	s.mu.Unlock()
	for _, stream := range streams {
		_ = stream.conn.Close()
	}
}

// pumpOut muxer 响应 → 隧道；EOF → MUX_CLOSE 并从表中移除。
func (m *muxStream) pumpOut() {
	defer func() {
		m.table.remove(m.id)
		_ = m.t.writeAppFrame(frameMuxClose, streamIDBody(m.id))
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := m.conn.Read(buf)
		if n > 0 {
			body := make([]byte, 4+n)
			binary.BigEndian.PutUint32(body[:4], m.id)
			copy(body[4:], buf[:n])
			if err := m.t.writeAppFrame(frameMuxData, body); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// ---- 控制通道（streamID 0）：NAS 请求配对记录，助手回传 ----

const controlStreamID uint32 = 0

type controlRequest struct {
	Op    string   `json:"op"`
	UDIDs []string `json:"udids,omitempty"`
}

// handleControlMessage 处理 NAS 经控制通道下发的 JSON 指令。
func (t *tunnelConn) handleControlMessage(data []byte) {
	var req controlRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	switch req.Op {
	case "need-pair-records":
		records, err := readPairRecords(req.UDIDs)
		if err != nil {
			// 权限等阻塞项：回一条带说明的错误，由 NAS 写日志并在页面提示。
			t.writeControl(map[string]any{"op": "pair-record-error", "error": err.Error()})
			return
		}
		if len(records) == 0 {
			t.writeControl(map[string]any{"op": "pair-record-error", "error": "no matching pairing record on this computer"})
			return
		}
		for _, rec := range records {
			t.writeControl(encodePairRecord(rec))
		}
	}
}

func (t *tunnelConn) writeControl(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	body := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(body, controlStreamID)
	copy(body[4:], raw)
	_ = t.writeAppFrame(frameMuxData, body)
}
