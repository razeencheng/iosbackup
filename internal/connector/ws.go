package connector

import (
	"crypto/sha1" //nolint:gosec // RFC 6455 Sec-WebSocket-Accept requires SHA-1
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsOpcodeText   byte = 0x1
	wsOpcodeBinary byte = 0x2
	wsOpcodeClose  byte = 0x8
	wsOpcodePing   byte = 0x9
	wsOpcodePong   byte = 0xA

	wsCloseProtocolError uint16 = 1002
	wsCloseMessageTooBig uint16 = 1009

	DefaultWriteTimeout = 30 * time.Second
)

var ErrTunnelClosed = errors.New("connector tunnel closed by peer")

type WSConn struct {
	rw           net.Conn
	br           io.Reader
	wmu          sync.Mutex
	rmu          sync.Mutex
	readTimeout  time.Duration
	writeTimeout time.Duration
}

func ComputeWebSocketAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func HeaderHasToken(values []string, target string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), target) {
				return true
			}
		}
	}
	return false
}

func ValidateUpgradeRequest(r *http.Request) (int, error) {
	if r.Method != http.MethodGet {
		return http.StatusMethodNotAllowed, errors.New("websocket upgrade requires GET")
	}
	if !HeaderHasToken(r.Header.Values("Upgrade"), "websocket") ||
		!HeaderHasToken(r.Header.Values("Connection"), "upgrade") {
		return http.StatusBadRequest, errors.New("missing websocket upgrade headers")
	}
	ver := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version"))
	if ver == "" {
		return http.StatusBadRequest, errors.New("missing Sec-WebSocket-Version")
	}
	if ver != "13" {
		return http.StatusUpgradeRequired, errors.New("unsupported Sec-WebSocket-Version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decoded, err := base64.StdEncoding.DecodeString(key)
	if key == "" || err != nil || len(decoded) != 16 {
		return http.StatusBadRequest, errors.New("invalid Sec-WebSocket-Key")
	}
	return 0, nil
}

func Upgrade(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	if status, err := ValidateUpgradeRequest(r); err != nil {
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", http.MethodGet)
		}
		if status == http.StatusUpgradeRequired {
			w.Header().Set("Sec-WebSocket-Version", "13")
		}
		http.Error(w, err.Error(), status)
		return nil, err
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket upgrade unsupported", http.StatusInternalServerError)
		return nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(DefaultWriteTimeout))
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + ComputeWebSocketAccept(strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))) + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return &WSConn{rw: conn, br: rw.Reader, writeTimeout: DefaultWriteTimeout}, nil
}

func (c *WSConn) Close() error { return c.rw.Close() }

func (c *WSConn) SetReadDeadline(t time.Time) error { return c.rw.SetReadDeadline(t) }

// SetReadTimeout 为后续每帧读取启用滑动读超时（<=0 表示不自动刷新）。
func (c *WSConn) SetReadTimeout(d time.Duration) {
	c.rmu.Lock()
	c.readTimeout = d
	c.rmu.Unlock()
	if d > 0 {
		_ = c.rw.SetReadDeadline(time.Now().Add(d))
	} else {
		_ = c.rw.SetReadDeadline(time.Time{})
	}
}

func (c *WSConn) SetWriteTimeout(d time.Duration) {
	c.wmu.Lock()
	c.writeTimeout = d
	c.wmu.Unlock()
}

func (c *WSConn) refreshReadDeadline() {
	c.rmu.Lock()
	d := c.readTimeout
	c.rmu.Unlock()
	if d > 0 {
		_ = c.rw.SetReadDeadline(time.Now().Add(d))
	}
}

func (c *WSConn) ReadMessage() (byte, []byte, error) {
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
			_ = c.WriteClose(wsCloseProtocolError, "fragmented or reserved frames unsupported")
			return 0, nil, errors.New("websocket fragmented or reserved frame")
		}
		if !masked {
			// RFC 6455 §5.1 requires client-to-server frames to be masked.
			_ = c.WriteClose(wsCloseProtocolError, "client frames must be masked")
			return 0, nil, errors.New("websocket client frame unmasked")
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
		if isControl && length > WSControlMaxLen {
			_ = c.WriteClose(wsCloseProtocolError, "control frame payload too large")
			return 0, nil, errors.New("websocket control frame too large")
		}
		if length > FrameMaxPayload {
			_ = c.WriteClose(wsCloseMessageTooBig, "message too large")
			return 0, nil, errors.New("websocket message too large")
		}

		var mask [4]byte
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return 0, nil, err
		}
		payload := make([]byte, int(length))
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		for i := range payload {
			payload[i] ^= mask[i%4]
		}

		switch opcode {
		case wsOpcodeClose:
			return wsOpcodeClose, payload, nil
		case wsOpcodePing:
			if err := c.WriteMessage(wsOpcodePong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case wsOpcodePong:
			continue
		case wsOpcodeText, wsOpcodeBinary:
			return opcode, payload, nil
		default:
			_ = c.WriteClose(wsCloseProtocolError, "unsupported opcode")
			return 0, nil, fmt.Errorf("websocket unsupported opcode %#x", opcode)
		}
	}
}

func (c *WSConn) WriteClose(code uint16, reason string) error {
	if len(reason) > int(WSControlMaxLen)-2 {
		reason = reason[:int(WSControlMaxLen)-2]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	return c.writeMessageWithTimeout(wsOpcodeClose, payload, 2*time.Second)
}

func (c *WSConn) WriteMessage(opcode byte, payload []byte) error {
	return c.writeMessageWithTimeout(opcode, payload, 0)
}

func (c *WSConn) writeMessageWithTimeout(opcode byte, payload []byte, override time.Duration) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	timeout := override
	if timeout <= 0 {
		timeout = c.writeTimeout
	}
	if timeout <= 0 {
		timeout = DefaultWriteTimeout
	}
	var head [10]byte
	head[0] = 0x80 | opcode
	n := len(payload)
	headLen := 2
	switch {
	case n < 126:
		head[1] = byte(n)
	case n < 65536:
		head[1] = 126
		binary.BigEndian.PutUint16(head[2:4], uint16(n))
		headLen = 4
	default:
		head[1] = 127
		binary.BigEndian.PutUint64(head[2:10], uint64(n))
		headLen = 10
	}
	frame := make([]byte, headLen+n)
	copy(frame[:headLen], head[:headLen])
	copy(frame[headLen:], payload)
	_ = c.rw.SetWriteDeadline(time.Now().Add(timeout))
	_, err := c.rw.Write(frame)
	_ = c.rw.SetWriteDeadline(time.Time{})
	return err
}

func (c *WSConn) ReadAppFrame() (byte, []byte, error) {
	for {
		opcode, payload, err := c.ReadMessage()
		if err != nil {
			return 0, nil, err
		}
		if opcode == wsOpcodeClose {
			return 0, nil, ErrTunnelClosed
		}
		frameType, body, err := ParseAppFrame(payload)
		if err != nil {
			return 0, nil, err
		}
		if frameType == FramePing {
			if uint64(len(body)) > WSControlMaxLen {
				body = body[:WSControlMaxLen]
			}
			if err := c.WriteAppFrame(FramePong, body); err != nil {
				return 0, nil, err
			}
			continue
		}
		return frameType, body, nil
	}
}

func (c *WSConn) WriteAppFrame(frameType byte, body []byte) error {
	return c.WriteMessage(wsOpcodeBinary, EncodeAppFrame(frameType, body))
}
