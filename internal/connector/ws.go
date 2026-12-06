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

	wsControlMaxLen uint64 = 125

	wsCloseProtocolError uint16 = 1002
	wsCloseMessageTooBig uint16 = 1009
)

var ErrTunnelClosed = errors.New("connector tunnel closed by peer")

type WSConn struct {
	rw  net.Conn
	br  io.Reader
	wmu sync.Mutex
}

func NewWSConnForTest(rw net.Conn, br io.Reader) *WSConn {
	return &WSConn{rw: rw, br: br}
}

func ComputeWebSocketAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerHasToken(values []string, target string) bool {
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
	if !headerHasToken(r.Header.Values("Upgrade"), "websocket") ||
		!headerHasToken(r.Header.Values("Connection"), "upgrade") {
		return http.StatusBadRequest, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key")) == "" {
		return http.StatusBadRequest, errors.New("missing Sec-WebSocket-Key")
	}
	return 0, nil
}

func Upgrade(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	if status, err := ValidateUpgradeRequest(r); err != nil {
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", http.MethodGet)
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
	return &WSConn{rw: conn, br: rw.Reader}, nil
}

func (c *WSConn) Close() error { return c.rw.Close() }

func (c *WSConn) SetReadDeadline(t time.Time) error { return c.rw.SetReadDeadline(t) }

func (c *WSConn) ReadMessage() (byte, []byte, error) {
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
		if isControl && length > wsControlMaxLen {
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
	if len(reason) > int(wsControlMaxLen)-2 {
		reason = reason[:int(wsControlMaxLen)-2]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	_ = c.rw.SetWriteDeadline(time.Now().Add(2 * time.Second))
	err := c.WriteMessage(wsOpcodeClose, payload)
	_ = c.rw.SetWriteDeadline(time.Time{})
	return err
}

func (c *WSConn) WriteMessage(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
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
	_, err := c.rw.Write(frame)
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
			_ = c.WriteAppFrame(FramePong, body)
			continue
		}
		return frameType, body, nil
	}
}

func (c *WSConn) WriteAppFrame(frameType byte, body []byte) error {
	return c.WriteMessage(wsOpcodeBinary, EncodeAppFrame(frameType, body))
}
