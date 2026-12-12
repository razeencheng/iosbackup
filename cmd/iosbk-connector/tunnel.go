package main

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"iosbackup/internal/connector"
)

type wsClient struct {
	conn         net.Conn
	br           *bufio.Reader
	wmu          sync.Mutex
	rmu          sync.Mutex
	readTimeout  time.Duration
	writeTimeout time.Duration
}

func wsDialAddress(u *url.URL) (string, error) {
	if u.Host == "" {
		return "", fmt.Errorf("missing host in %q", u.String())
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "ws":
			port = "80"
		case "wss":
			port = "443"
		default:
			return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
		}
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

func wsDial(rawURL, bearerToken string, skipVerify bool) (*wsClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	dialAddr, err := wsDialAddress(u)
	if err != nil {
		return nil, err
	}
	var conn net.Conn
	d := net.Dialer{Timeout: dialTimeout}
	switch u.Scheme {
	case "ws":
		conn, err = d.Dial("tcp", dialAddr)
	case "wss":
		conn, err = tls.DialWithDialer(&d, "tcp", dialAddr, &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ServerName:         u.Hostname(),
			InsecureSkipVerify: skipVerify,
		})
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	// 握手阶段统一受 dialTimeout 限制，避免半开或异常代理永久阻塞。
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))

	keyRaw := make([]byte, 16)
	if _, err := rand.Read(keyRaw); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw)
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n"
	if bearerToken != "" {
		req += "Authorization: Bearer " + bearerToken + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, wsUpgradeRejectedError(resp.StatusCode)
	}
	if !connector.HeaderHasToken(resp.Header.Values("Upgrade"), "websocket") ||
		!connector.HeaderHasToken(resp.Header.Values("Connection"), "upgrade") {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade response missing Upgrade/Connection headers")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != connector.ComputeWebSocketAccept(key) {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket accept mismatch")
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsClient{conn: conn, br: br, writeTimeout: connector.DefaultWriteTimeout}, nil
}

func wsUpgradeRejectedError(status int) error {
	switch status {
	case http.StatusConflict:
		return errors.New("upgrade rejected: HTTP 409 (another connector tunnel is already active on the server; close it and retry with a new pairing code)")
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return fmt.Errorf("upgrade rejected: HTTP %d (a reverse proxy or SSO portal redirected %s; bypass forward-auth for %s and ensure WebSocket Upgrade and Authorization headers are forwarded)", status, wsPath, wsPath)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("upgrade rejected: HTTP %d (session token rejected or blocked by proxy; ensure Authorization header pass-through and retry with a new pairing code)", status)
	default:
		return fmt.Errorf("upgrade rejected: HTTP %d", status)
	}
}

func (c *wsClient) Close() error                      { return c.conn.Close() }
func (c *wsClient) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

func (c *wsClient) SetReadTimeout(d time.Duration) {
	c.rmu.Lock()
	c.readTimeout = d
	c.rmu.Unlock()
	if d > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(d))
	} else {
		_ = c.conn.SetReadDeadline(time.Time{})
	}
}

func (c *wsClient) refreshReadDeadline() {
	c.rmu.Lock()
	d := c.readTimeout
	c.rmu.Unlock()
	if d > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(d))
	}
}

func (c *wsClient) readMessage() (byte, []byte, error) {
	for {
		c.refreshReadDeadline()
		var head [2]byte
		if _, err := io.ReadFull(c.br, head[:]); err != nil {
			return 0, nil, err
		}
		fin := head[0]&0x80 != 0
		rsv := head[0]&0x70 != 0
		opcode := head[0] & 0x0F
		masked := head[1]&0x80 != 0
		if !fin || rsv {
			return 0, nil, errors.New("fragmented or reserved websocket frame unsupported")
		}
		if masked {
			return 0, nil, errors.New("server websocket frame must not be masked")
		}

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
		isControl := opcode >= 0x8
		if isControl && length > connector.WSControlMaxLen {
			return 0, nil, errors.New("websocket control frame too large")
		}
		if length > connector.FrameMaxPayload {
			return 0, nil, errors.New("websocket message too large")
		}

		payload := make([]byte, int(length))
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		switch opcode {
		case 0x8:
			return 0x8, payload, nil
		case 0x9:
			if err := c.writeMessage(0xA, payload); err != nil {
				return 0, nil, err
			}
			continue
		case 0xA:
			continue
		case 0x1, 0x2:
			return opcode, payload, nil
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode %#x", opcode)
		}
	}
}

func (c *wsClient) writeMessage(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	timeout := c.writeTimeout
	if timeout <= 0 {
		timeout = connector.DefaultWriteTimeout
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	var head [14]byte
	head[0] = 0x80 | opcode
	n := len(payload)
	headLen := 2
	switch {
	case n < 126:
		head[1] = 0x80 | byte(n)
	case n < 65536:
		head[1] = 0x80 | 126
		binary.BigEndian.PutUint16(head[2:4], uint16(n))
		headLen = 4
	default:
		head[1] = 0x80 | 127
		binary.BigEndian.PutUint64(head[2:10], uint64(n))
		headLen = 10
	}
	copy(head[headLen:headLen+4], mask[:])
	headLen += 4
	frame := make([]byte, headLen+n)
	copy(frame[:headLen], head[:headLen])
	for i := range payload {
		frame[headLen+i] = payload[i] ^ mask[i%4]
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
	_, err := c.conn.Write(frame)
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

var errTunnelDisconnected = errors.New("server disconnected tunnel")

type tunnelConn struct {
	ws        *wsClient
	muxerAddr string
}

func newTunnelConn(ws *wsClient) *tunnelConn { return &tunnelConn{ws: ws} }

func (t *tunnelConn) writeAppFrame(ft byte, body []byte) error {
	return t.ws.writeMessage(0x2, connector.EncodeAppFrame(ft, body))
}

func (t *tunnelConn) readAppFrame() (byte, []byte, error) {
	for {
		opcode, payload, err := t.ws.readMessage()
		if err != nil {
			return 0, nil, err
		}
		if opcode == 0x8 {
			if len(payload) >= 2 {
				code := binary.BigEndian.Uint16(payload[:2])
				reason := string(payload[2:])
				if code == 1000 && reason == "disconnected" {
					return 0, nil, errTunnelDisconnected
				}
				if reason != "" {
					return 0, nil, fmt.Errorf("server closed tunnel (code=%d reason=%s)", code, reason)
				}
				return 0, nil, fmt.Errorf("server closed tunnel (code=%d)", code)
			}
			return 0, nil, fmt.Errorf("server closed tunnel")
		}
		ft, body, err := connector.ParseAppFrame(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("invalid frame from server: %w", err)
		}
		if ft == connector.FramePing {
			if uint64(len(body)) > connector.WSControlMaxLen {
				body = body[:connector.WSControlMaxLen]
			}
			if err := t.writeAppFrame(connector.FramePong, body); err != nil {
				return 0, nil, err
			}
			continue
		}
		return ft, body, nil
	}
}

type muxStream struct {
	id              uint32
	conn            net.Conn
	t               *tunnelConn
	table           *streamTable
	writeCh         chan []byte
	done            chan struct{}
	closeOnce       sync.Once
	remoteCloseOnce sync.Once
	remoteClosed    atomic.Bool
}

func (m *muxStream) close(remote bool) {
	if remote {
		m.remoteClosed.Store(true)
	}
	m.closeOnce.Do(func() {
		close(m.done)
		_ = m.conn.Close()
	})
}

// finishRemoteWrites 标记对端已关闭写方向，通知 pumpIn 在排空 writeCh 剩余数据后再关闭本地连接。
func (m *muxStream) finishRemoteWrites() {
	m.remoteClosed.Store(true)
	m.remoteCloseOnce.Do(func() {
		close(m.writeCh)
	})
}

func (m *muxStream) enqueue(data []byte, cancel <-chan struct{}) bool {
	select {
	case m.writeCh <- data:
		return true
	case <-m.done:
		return false
	case <-cancel:
		return false
	default:
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case m.writeCh <- data:
		return true
	case <-m.done:
		return false
	case <-cancel:
		return false
	case <-timer.C:
		return false
	}
}

func (t *tunnelConn) pump(muxerAddr string) error {
	t.muxerAddr = muxerAddr
	network, address := parseAddr(muxerAddr)
	streams := newStreamTable()

	type incoming struct {
		ft   byte
		body []byte
		err  error
	}
	frames := make(chan incoming, 32)
	ctrlCh := make(chan []byte, 4)
	wsDone := make(chan struct{})
	var wsDoneOnce sync.Once
	closeWSDone := func() { wsDoneOnce.Do(func() { close(wsDone) }) }
	defer closeWSDone()
	// 控制消息（如 ReadPairRecord RPC）可能等待数秒，放到独立有界协程执行，避免阻塞普通数据流分发。
	go func() {
		for {
			select {
			case <-wsDone:
				return
			case data := <-ctrlCh:
				select {
				case <-wsDone:
					return
				default:
				}
				t.handleControlMessage(data)
			}
		}
	}()
	go func() {
		defer closeWSDone()
		for {
			ft, body, err := t.readAppFrame()
			if err != nil {
				closeWSDone()
				frames <- incoming{err: err}
				return
			}
			frames <- incoming{ft: ft, body: body}
		}
	}()

	for item := range frames {
		if item.err != nil {
			streams.closeAll()
			if errors.Is(item.err, errTunnelDisconnected) {
				return nil
			}
			return item.err
		}
		switch item.ft {
		case connector.FrameMuxOpen:
			id, _, ok := connector.SplitStreamBody(item.body)
			if !ok || id == connector.ControlStreamID {
				continue
			}
			if _, err := streams.open(id, network, address, t); err != nil {
				_ = t.writeAppFrame(connector.FrameMuxClose, connector.EncodeStreamBody(id, nil))
			}
		case connector.FrameMuxData:
			id, data, ok := connector.SplitStreamBody(item.body)
			if !ok {
				continue
			}
			if id == connector.ControlStreamID {
				select {
				case ctrlCh <- data:
				default:
				}
				continue
			}
			// 仅向已打开流写入；迟到或已关闭流的数据直接丢弃，不复活新连接。
			stream := streams.get(id)
			if stream == nil {
				continue
			}
			if !stream.enqueue(data, wsDone) {
				streams.closeLocal(id)
			}
		case connector.FrameMuxClose:
			id, _, ok := connector.SplitStreamBody(item.body)
			if ok && id != connector.ControlStreamID {
				streams.closeRemote(id)
			}
		}
	}
	streams.closeAll()
	return nil
}

type streamTable struct {
	mu      sync.Mutex
	streams map[uint32]*muxStream
}

func newStreamTable() *streamTable {
	return &streamTable{streams: make(map[uint32]*muxStream)}
}

func (s *streamTable) get(id uint32) *muxStream {
	s.mu.Lock()
	stream := s.streams[id]
	s.mu.Unlock()
	return stream
}

func (s *streamTable) open(id uint32, network, address string, t *tunnelConn) (*muxStream, error) {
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
	stream := &muxStream{
		id:      id,
		conn:    conn,
		t:       t,
		table:   s,
		writeCh: make(chan []byte, 64),
		done:    make(chan struct{}),
	}
	s.mu.Lock()
	if existing, ok := s.streams[id]; ok {
		s.mu.Unlock()
		_ = conn.Close()
		return existing, nil
	}
	s.streams[id] = stream
	s.mu.Unlock()
	go stream.pumpIn()
	go stream.pumpOut()
	return stream, nil
}

func (s *streamTable) remove(id uint32, target *muxStream) {
	s.mu.Lock()
	if s.streams[id] == target {
		delete(s.streams, id)
	}
	s.mu.Unlock()
}

func (s *streamTable) closeLocal(id uint32) {
	s.mu.Lock()
	stream := s.streams[id]
	delete(s.streams, id)
	s.mu.Unlock()
	if stream != nil {
		stream.close(false)
	}
}

func (s *streamTable) closeRemote(id uint32) {
	s.mu.Lock()
	stream := s.streams[id]
	delete(s.streams, id)
	s.mu.Unlock()
	if stream != nil {
		stream.finishRemoteWrites()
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
		stream.close(true)
	}
}

func (m *muxStream) pumpIn() {
	for {
		select {
		case <-m.done:
			return
		case data, ok := <-m.writeCh:
			if !ok {
				// 已排空 MUX_CLOSE 之前的所有待写数据，现在安全关闭本地 muxer 连接。
				m.close(true)
				return
			}
			_ = m.conn.SetWriteDeadline(time.Now().Add(connector.DefaultWriteTimeout))
			_, err := m.conn.Write(data)
			_ = m.conn.SetWriteDeadline(time.Time{})
			if err != nil {
				m.table.remove(m.id, m)
				m.close(false)
				return
			}
		}
	}
}

func (m *muxStream) pumpOut() {
	defer func() {
		m.table.remove(m.id, m)
		m.close(false)
		if !m.remoteClosed.Load() {
			_ = m.t.writeAppFrame(connector.FrameMuxClose, connector.EncodeStreamBody(m.id, nil))
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := m.conn.Read(buf)
		if n > 0 {
			if err := m.t.writeAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(m.id, buf[:n])); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type controlRequest struct {
	Op    string   `json:"op"`
	UDIDs []string `json:"udids,omitempty"`
}

func (t *tunnelConn) handleControlMessage(data []byte) {
	var req controlRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	switch req.Op {
	case "need-pair-records":
		res := readPairRecordsWithMuxer(t.muxerAddr, req.UDIDs)
		for _, rec := range res.Found {
			t.writeControl(encodePairRecord(rec))
		}
		if len(res.Missing) > 0 {
			t.writeControl(map[string]any{
				"op":    "pair-record-error",
				"kind":  "missing",
				"udids": res.Missing,
				"error": "no matching pairing record on this computer yet",
			})
		}
		if res.PermissionErr != nil {
			fmt.Fprintf(stderrWriter, "\nwarning: %v\n\n", res.PermissionErr)
			t.writeControl(map[string]any{
				"op":    "pair-record-error",
				"kind":  "permission",
				"udids": res.PermissionDenied,
				"error": res.PermissionErr.Error(),
			})
		}
	}
}

func (t *tunnelConn) writeControl(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = t.writeAppFrame(connector.FrameMuxData, connector.EncodeStreamBody(connector.ControlStreamID, raw))
}
