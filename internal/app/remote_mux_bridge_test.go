package app

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

// TestRemoteMuxBridgeStreams 验证伪 usbmuxd socket 与隧道帧的契约：
// 客户端连接 → MUX_OPEN(stream)；客户端字节 → DataOut；WriteData → 客户端收到；
// 关闭 → MUX_CLOSE。
func TestRemoteMuxBridgeStreams(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "usbmuxd-remote")
	bridge := newRemoteMuxBridge(socket)
	if err := bridge.Start(); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer bridge.Close()

	client, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		t.Fatalf("dial bridge socket: %v", err)
	}
	defer client.Close()

	// 1) 连接必须产生 OPEN 事件。
	var streamID uint32
	select {
	case ev := <-bridge.Events():
		if ev.Type != bridgeEventOpen {
			t.Fatalf("期望 OPEN 事件, got %v", ev.Type)
		}
		streamID = ev.StreamID
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 OPEN 事件")
	}

	// 2) 客户端写入必须出现在 DataOut（隧道上行）。
	if _, err := client.Write([]byte("list-devices")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	select {
	case chunk := <-bridge.DataOut():
		if chunk.StreamID != streamID || string(chunk.Data) != "list-devices" {
			t.Fatalf("上行数据不匹配: stream=%d data=%q", chunk.StreamID, chunk.Data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到上行数据")
	}

	// 3) WriteData 必须到达客户端（隧道下行）。
	if !bridge.WriteData(streamID, []byte("devices-plist")) {
		t.Fatal("WriteData 失败")
	}
	buf := make([]byte, 64)
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := client.Read(buf)
	if err != nil || string(buf[:n]) != "devices-plist" {
		t.Fatalf("下行数据不匹配: n=%d data=%q err=%v", n, buf[:n], err)
	}

	// 4) 客户端关闭必须产生 CLOSE 事件。
	client.Close()
	for {
		select {
		case ev := <-bridge.Events():
			if ev.Type == bridgeEventClose && ev.StreamID == streamID {
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("未收到 CLOSE 事件")
		}
	}
}
