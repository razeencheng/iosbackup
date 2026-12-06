package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 Sec-WebSocket-Accept requires SHA-1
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
	"time"
)

const wsControlMaxLen uint64 = 125

type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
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
	if resp.Header.Get("Sec-WebSocket-Accept") != wsClientAccept(key) {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket accept mismatch")
	}
	return &wsClient{conn: conn, br: br}, nil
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

func wsClientAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (c *wsClient) Close() error                      { return c.conn.Close() }
func (c *wsClient) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

func (c *wsClient) readMessage() (byte, []byte, error) {
	for {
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
		if isControl && length > wsControlMaxLen {
			return 0, nil, errors.New("websocket control frame too large")
		}
		if length > frameMaxPayload {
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
	_, err := c.conn.Write(frame)
	return err
}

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
		length := uint64(binary.BigEndian.Uint32(payload[2:6]))
		if length > frameMaxPayload || length != uint64(len(payload)-6) {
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

type muxStream struct {
	id    uint32
	conn  net.Conn
	t     *tunnelConn
	table *streamTable
}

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

	for item := range frames {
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
			if id == controlStreamID {
				t.handleControlMessage(data)
				continue
			}
			stream, err := streams.getOrCreate(id, network, address, t)
			if err != nil {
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
			id, _, ok := splitStream(item.body)
			if !ok || id == controlStreamID {
				continue
			}
			if _, err := streams.getOrCreate(id, network, address, t); err != nil {
				_ = t.writeAppFrame(frameMuxClose, streamIDBody(id))
			}
		}
	}
	streams.closeAll()
	return nil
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
	if existing, ok := s.streams[id]; ok {
		s.mu.Unlock()
		_ = conn.Close()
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

const controlStreamID uint32 = 0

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
		records, err := readPairRecords(req.UDIDs)
		if err != nil {
			fmt.Fprintf(stderrWriter, "\nwarning: %v\n\n", err)
			t.writeControl(map[string]any{
				"op":    "pair-record-error",
				"kind":  "permission",
				"udids": req.UDIDs,
				"error": err.Error(),
			})
			return
		}
		if len(records) == 0 {
			t.writeControl(map[string]any{
				"op":    "pair-record-error",
				"kind":  "missing",
				"udids": req.UDIDs,
				"error": "no matching pairing record on this computer yet",
			})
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
