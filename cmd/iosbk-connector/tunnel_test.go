package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newBufReader(r io.Reader) *bufio.Reader {
	return bufio.NewReader(r)
}

// serverWSWrite writes an unmasked server-to-client WebSocket binary frame.
func serverWSWrite(w io.Writer, ft byte, body []byte) error {
	app := make([]byte, 6+len(body))
	app[0] = frameMagic
	app[1] = ft
	binary.BigEndian.PutUint32(app[2:6], uint32(len(body)))
	copy(app[6:], body)

	head := []byte{0x82}
	n := len(app)
	switch {
	case n < 126:
		head = append(head, byte(n))
	case n < 65536:
		head = append(head, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		head = append(head, 127)
		head = append(head, ext[:]...)
	}
	frame := append(head, app...)
	_, err := w.Write(frame)
	return err
}

// serverWSRead reads a masked client-to-server WebSocket binary frame and parses the app frame.
func serverWSRead(br *bufio.Reader) (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return 0, nil, err
	}
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return payload[1], payload[6:], nil
}

func TestPumpDialOnOpen(t *testing.T) {
	muxer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer muxer.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		for {
			c, err := muxer.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	clientSide, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientSide.Close()
	serverSide, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer serverSide.Close()

	clientTunnel := newTunnelConn(&wsClient{conn: clientSide, br: bufio.NewReader(clientSide)})
	pumpErr := make(chan error, 1)
	go func() { pumpErr <- clientTunnel.pump("tcp://" + muxer.Addr().String()) }()

	if err := serverWSWrite(serverSide, frameMuxOpen, []byte{0, 0, 0, 5}); err != nil {
		t.Fatalf("write open: %v", err)
	}
	select {
	case <-accepted:
	case err := <-pumpErr:
		t.Fatalf("MUX_OPEN did not dial muxer, pump exited: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("MUX_OPEN timed out")
	}

	if err := serverWSWrite(serverSide, frameMuxData, append([]byte{0, 0, 0, 5}, []byte("hello")...)); err != nil {
		t.Fatalf("write data: %v", err)
	}
	_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
	srvReader := bufio.NewReader(serverSide)
	for {
		ft, body, err := serverWSRead(srvReader)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if ft != frameMuxData {
			continue
		}
		id, data, ok := splitStream(body)
		if ok && id == 5 && string(data) == "hello" {
			return
		}
	}
}

func TestHandleControlMessagePrintsPermissionErrorAndDistinguishesMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 permission test requires POSIX")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 permission check")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	clientSide, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientSide.Close()
	serverSide, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer serverSide.Close()

	clientTunnel := newTunnelConn(&wsClient{conn: clientSide, br: bufio.NewReader(clientSide)})
	srvReader := bufio.NewReader(serverSide)

	// 1. Missing record sends kind=missing (no stderr spam).
	emptyDir := t.TempDir()
	origDirs := lockdownDirsFn
	origErr := stderrWriter
	var errBuf bytes.Buffer
	stderrWriter = &errBuf
	lockdownDirsFn = func() []string { return []string{emptyDir} }
	defer func() {
		lockdownDirsFn = origDirs
		stderrWriter = origErr
	}()

	reqBytes, _ := json.Marshal(map[string]any{"op": "need-pair-records", "udids": []string{"NEW-UDID-1"}})
	clientTunnel.handleControlMessage(reqBytes)

	_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
	ft, body, err := serverWSRead(srvReader)
	if err != nil || ft != frameMuxData {
		t.Fatalf("expected control frame: ft=%#x err=%v", ft, err)
	}
	_, payload, ok := splitStream(body)
	if !ok {
		t.Fatal("invalid control payload")
	}
	var resp map[string]any
	if err := json.Unmarshal(payload, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["op"] != "pair-record-error" || resp["kind"] != "missing" {
		t.Fatalf("expected kind=missing, got %+v", resp)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("missing record should not print stderr warning: %q", errBuf.String())
	}

	// 2. Unreadable directory prints guidance to stderr and sends kind=permission.
	lockedDir := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(lockedDir, 0o700)
	lockdownDirsFn = func() []string { return []string{lockedDir} }

	clientTunnel.handleControlMessage(reqBytes)
	ft, body, err = serverWSRead(srvReader)
	if err != nil || ft != frameMuxData {
		t.Fatalf("expected permission error control frame: ft=%#x err=%v", ft, err)
	}
	_, payload, _ = splitStream(body)
	resp = nil
	_ = json.Unmarshal(payload, &resp)
	if resp["op"] != "pair-record-error" || resp["kind"] != "permission" {
		t.Fatalf("expected kind=permission, got %+v", resp)
	}
	if !strings.Contains(errBuf.String(), "cannot read pairing records") {
		t.Fatalf("expected terminal permission warning, got %q", errBuf.String())
	}
}
