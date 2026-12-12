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

	"iosbackup/internal/connector"
)

func newBufReader(r io.Reader) *bufio.Reader {
	return bufio.NewReader(r)
}

func serverWSWrite(w io.Writer, ft byte, body []byte) error {
	app := connector.EncodeAppFrame(ft, body)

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

	if err := serverWSWrite(serverSide, connector.FrameMuxOpen, []byte{0, 0, 0, 5}); err != nil {
		t.Fatalf("write open: %v", err)
	}
	select {
	case <-accepted:
	case err := <-pumpErr:
		t.Fatalf("MUX_OPEN did not dial muxer, pump exited: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("MUX_OPEN timed out")
	}

	if err := serverWSWrite(serverSide, connector.FrameMuxData, append([]byte{0, 0, 0, 5}, []byte("hello")...)); err != nil {
		t.Fatalf("write data: %v", err)
	}
	_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
	srvReader := bufio.NewReader(serverSide)
	for {
		ft, body, err := serverWSRead(srvReader)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if ft != connector.FrameMuxData {
			continue
		}
		id, data, ok := connector.SplitStreamBody(body)
		if ok && id == 5 && string(data) == "hello" {
			return
		}
	}
}

func TestPumpDoesNotResurrectClosedStreamOnLateData(t *testing.T) {
	muxer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer muxer.Close()
	accepted := make(chan struct{}, 4)
	go func() {
		for {
			c, err := muxer.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = c.Close()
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
	go func() { _ = clientTunnel.pump("tcp://" + muxer.Addr().String()) }()

	// 未 OPEN 直接发 DATA 不应拨号。
	if err := serverWSWrite(serverSide, connector.FrameMuxData, connector.EncodeStreamBody(99, []byte("orphan"))); err != nil {
		t.Fatal(err)
	}
	// 正常 OPEN -> 立刻 CLOSE -> 迟到 DATA 不应再次拨号。
	if err := serverWSWrite(serverSide, connector.FrameMuxOpen, connector.EncodeStreamBody(7, nil)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected initial dial for stream 7")
	}
	if err := serverWSWrite(serverSide, connector.FrameMuxClose, connector.EncodeStreamBody(7, nil)); err != nil {
		t.Fatal(err)
	}
	if err := serverWSWrite(serverSide, connector.FrameMuxData, connector.EncodeStreamBody(7, []byte("late"))); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
		t.Fatal("late MUX_DATA resurrected a closed or unknown stream")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestPumpDrainsDataBeforeRemoteClose(t *testing.T) {
	muxer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer muxer.Close()
	received := make(chan string, 1)
	go func() {
		c, err := muxer.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		all, _ := io.ReadAll(c)
		received <- string(all)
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
	go func() { _ = clientTunnel.pump("tcp://" + muxer.Addr().String()) }()

	// 连续紧挨发送 OPEN + DATA + CLOSE，验证 pumpIn 排空全部待写数据后再关闭本地连接。
	var burst bytes.Buffer
	_ = serverWSWrite(&burst, connector.FrameMuxOpen, connector.EncodeStreamBody(11, nil))
	_ = serverWSWrite(&burst, connector.FrameMuxData, connector.EncodeStreamBody(11, []byte("part1-")))
	_ = serverWSWrite(&burst, connector.FrameMuxData, connector.EncodeStreamBody(11, []byte("part2-tail")))
	_ = serverWSWrite(&burst, connector.FrameMuxClose, connector.EncodeStreamBody(11, nil))
	if _, err := serverSide.Write(burst.Bytes()); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-received:
		if got != "part1-part2-tail" {
			t.Fatalf("muxer received %q, want %q", got, "part1-part2-tail")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for drained payload before close")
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

	origDirs := lockdownDirsFn
	origErr := stderrWriter
	var errBuf bytes.Buffer
	stderrWriter = &errBuf
	defer func() {
		lockdownDirsFn = origDirs
		stderrWriter = origErr
	}()

	reqBytes, _ := json.Marshal(map[string]any{"op": "need-pair-records", "udids": []string{"NEW-UDID-1"}})

	t.Run("missing_record_sends_missing_without_stderr", func(t *testing.T) {
		emptyDir := t.TempDir()
		lockdownDirsFn = func() []string { return []string{emptyDir} }

		clientTunnel.handleControlMessage(reqBytes)

		_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
		ft, body, err := serverWSRead(srvReader)
		if err != nil || ft != connector.FrameMuxData {
			t.Fatalf("expected control frame: ft=%#x err=%v", ft, err)
		}
		_, payload, ok := connector.SplitStreamBody(body)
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
	})

	t.Run("unreadable_dir_prints_guidance_and_sends_permission", func(t *testing.T) {
		lockedDir := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(lockedDir, 0o700)
		lockdownDirsFn = func() []string { return []string{lockedDir} }

		clientTunnel.handleControlMessage(reqBytes)
		_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
		ft, body, err := serverWSRead(srvReader)
		if err != nil || ft != connector.FrameMuxData {
			t.Fatalf("expected permission error control frame: ft=%#x err=%v", ft, err)
		}
		_, payload, _ := connector.SplitStreamBody(body)
		var resp map[string]any
		_ = json.Unmarshal(payload, &resp)
		if resp["op"] != "pair-record-error" || resp["kind"] != "permission" {
			t.Fatalf("expected kind=permission, got %+v", resp)
		}
		if !strings.Contains(errBuf.String(), "cannot read pairing records") {
			t.Fatalf("expected terminal permission warning, got %q", errBuf.String())
		}
	})

	t.Run("partial_batch_sends_found_and_reports_missing_separately", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "FOUND-1.plist"), []byte("plist-body"), 0o600); err != nil {
			t.Fatal(err)
		}
		lockdownDirsFn = func() []string { return []string{dir} }
		batchReq, _ := json.Marshal(map[string]any{"op": "need-pair-records", "udids": []string{"FOUND-1", "MISSING-2"}})

		clientTunnel.handleControlMessage(batchReq)
		_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))

		ft1, body1, err := serverWSRead(srvReader)
		if err != nil || ft1 != connector.FrameMuxData {
			t.Fatalf("expected first control frame: ft=%#x err=%v", ft1, err)
		}
		_, p1, _ := connector.SplitStreamBody(body1)
		var msg1 map[string]any
		_ = json.Unmarshal(p1, &msg1)
		if msg1["op"] != "pair-record" || msg1["udid"] != "FOUND-1" {
			t.Fatalf("expected pair-record for FOUND-1, got %+v", msg1)
		}

		ft2, body2, err := serverWSRead(srvReader)
		if err != nil || ft2 != connector.FrameMuxData {
			t.Fatalf("expected second control frame: ft=%#x err=%v", ft2, err)
		}
		_, p2, _ := connector.SplitStreamBody(body2)
		var msg2 map[string]any
		_ = json.Unmarshal(p2, &msg2)
		udids, _ := msg2["udids"].([]any)
		if msg2["op"] != "pair-record-error" || msg2["kind"] != "missing" || len(udids) != 1 || udids[0] != "MISSING-2" {
			t.Fatalf("expected missing report only for MISSING-2, got %+v", msg2)
		}
	})
}

func serverWSWriteClose(w io.Writer, code uint16, reason string) error {
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	head := []byte{0x88, byte(len(payload))}
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func TestPumpServerGracefulDisconnectReturnsNil(t *testing.T) {
	t.Run("normal_1000_disconnected_returns_nil", func(t *testing.T) {
		serverSide, clientSide := net.Pipe()
		defer serverSide.Close()
		defer clientSide.Close()

		tc := newTunnelConn(&wsClient{conn: clientSide, br: newBufReader(clientSide)})
		done := make(chan error, 1)
		go func() { done <- tc.pump("tcp://127.0.0.1:1") }()

		if err := serverWSWriteClose(serverSide, 1000, "disconnected"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("expected nil error on graceful server disconnect, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pump did not exit after close frame")
		}
	})

	t.Run("failure_close_preserves_reason_error", func(t *testing.T) {
		serverSide, clientSide := net.Pipe()
		defer serverSide.Close()
		defer clientSide.Close()

		tc := newTunnelConn(&wsClient{conn: clientSide, br: newBufReader(clientSide)})
		done := make(chan error, 1)
		go func() { done <- tc.pump("tcp://127.0.0.1:1") }()

		if err := serverWSWriteClose(serverSide, 1000, "api.device_locked"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "api.device_locked") {
				t.Fatalf("expected error containing api.device_locked, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pump did not exit after failure close frame")
		}
	})
}

func TestPumpControlMessageDoesNotBlockDataStreams(t *testing.T) {
	// 构造一个首连接挂起 1.5s（模拟慢速 ReadPairRecord RPC）、后续连接正常回显的假 muxer。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	rpcStarted := make(chan struct{})
	rpcRelease := make(chan struct{})
	defer close(rpcRelease)
	go func() {
		connIdx := 0
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connIdx++
			if connIdx == 1 {
				close(rpcStarted)
				go func(nc net.Conn) {
					defer nc.Close()
					select {
					case <-rpcRelease:
					case <-time.After(2 * time.Second):
					}
				}(c)
				continue
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_, _ = io.Copy(nc, nc)
			}(c)
		}
	}()

	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	defer clientSide.Close()

	tc := newTunnelConn(&wsClient{conn: clientSide, br: newBufReader(clientSide)})
	pumpDone := make(chan error, 1)
	go func() { pumpDone <- tc.pump("tcp://" + ln.Addr().String()) }()

	// 先发送会阻塞在慢速 RPC 的控制消息，再立即打开普通数据流并收发数据。
	ctrlReq, _ := json.Marshal(map[string]any{"op": "need-pair-records", "udids": []string{"SLOW-UDID"}})
	if err := serverWSWrite(serverSide, connector.FrameMuxData, connector.EncodeStreamBody(connector.ControlStreamID, ctrlReq)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rpcStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("control RPC did not start")
	}

	start := time.Now()
	if err := serverWSWrite(serverSide, connector.FrameMuxOpen, connector.EncodeStreamBody(7, nil)); err != nil {
		t.Fatal(err)
	}
	if err := serverWSWrite(serverSide, connector.FrameMuxData, connector.EncodeStreamBody(7, []byte("fast-echo"))); err != nil {
		t.Fatal(err)
	}
	srvReader := newBufReader(serverSide)
	_ = serverSide.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
	ft, body, err := serverWSRead(srvReader)
	if err != nil {
		t.Fatalf("data stream was blocked by control RPC (elapsed=%v): %v", time.Since(start), err)
	}
	id, payload, ok := connector.SplitStreamBody(body)
	if ft != connector.FrameMuxData || !ok || id != 7 || string(payload) != "fast-echo" {
		t.Fatalf("unexpected echo frame: ft=%#x id=%d payload=%q", ft, id, payload)
	}

	_ = serverWSWriteClose(serverSide, 1000, "disconnected")
	select {
	case err := <-pumpDone:
		if err != nil {
			t.Fatalf("pump exit error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not exit")
	}
}

func TestPumpInWriteErrorAfterCloseRemoteClosesConn(t *testing.T) {
	muxServer, muxClient := net.Pipe()
	// 立刻关闭对端，使 pumpIn 写入 muxClient 必然返回错误，同时在写入前先调用 closeRemote 把流移出表。
	_ = muxServer.Close()

	wsServer, wsClientConn := net.Pipe()
	defer wsServer.Close()
	defer wsClientConn.Close()
	go func() { _, _ = io.Copy(io.Discard, wsServer) }()

	table := newStreamTable()
	m := &muxStream{
		id:      42,
		conn:    muxClient,
		t:       newTunnelConn(&wsClient{conn: wsClientConn, br: newBufReader(wsClientConn)}),
		table:   table,
		writeCh: make(chan []byte, 4),
		done:    make(chan struct{}),
	}
	table.mu.Lock()
	table.streams[m.id] = m
	table.mu.Unlock()

	m.writeCh <- []byte("trigger-write-error")
	// 模拟远端先发 MUX_CLOSE，stream 从表删除并关闭 writeCh，随后 pumpIn 排空写入报错。
	table.closeRemote(m.id)

	inDone := make(chan struct{})
	outDone := make(chan struct{})
	go func() { defer close(inDone); m.pumpIn() }()
	go func() { defer close(outDone); m.pumpOut() }()

	select {
	case <-inDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpIn did not exit")
	}
	select {
	case <-m.done:
	case <-time.After(2 * time.Second):
		t.Fatal("muxStream.done was not closed after write error post-closeRemote (FD/goroutine leak)")
	}
	select {
	case <-outDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpOut did not exit after muxStream close")
	}
}
