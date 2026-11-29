package main

import (
	"bufio"
	"net"
	"testing"
	"time"
)

// ---- 回归测试：MUX_OPEN 必须让助手拨号 muxer，且数据双向转发 ----
// 这两点曾各有一个 bug：助手忽略 MUX_OPEN 导致客户端超时；
// 流表关闭时误用包级全局表。

// TestPumpDialOnOpen 直接驱动 pump：MUX_OPEN 必拨号，MUX_DATA 双向回传。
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

	// 真实 TCP 连接对冒充隧道传输层（net.Pipe 无缓冲会造成读写互锁）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	testConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer testConn.Close()
	serverConn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer serverConn.Close()
	serverTunnel := newTunnelConn(&wsClient{conn: serverConn, br: bufio.NewReader(serverConn)})
	testTunnel := newTunnelConn(&wsClient{conn: testConn, br: bufio.NewReader(testConn)})
	pumpErr := make(chan error, 1)
	go func() { pumpErr <- serverTunnel.pump("tcp://" + muxer.Addr().String()) }()

	// MUX_OPEN(stream=5) 必须触发拨号。
	if err := testTunnel.writeAppFrame(frameMuxOpen, []byte{0, 0, 0, 5}); err != nil {
		t.Fatalf("write open: %v", err)
	}
	select {
	case <-accepted:
	case err := <-pumpErr:
		t.Fatalf("MUX_OPEN 未触发拨号，pump 退出: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("MUX_OPEN 未触发拨号")
	}

	// MUX_DATA(stream=5, "hello") 必须原样回传。
	if err := testTunnel.writeAppFrame(frameMuxData, append([]byte{0, 0, 0, 5}, []byte("hello")...)); err != nil {
		t.Fatalf("write data: %v", err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("未收到 muxer 回程数据")
		default:
		}
		ft, body, err := testTunnel.readAppFrame()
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
