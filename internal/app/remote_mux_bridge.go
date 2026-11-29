package app

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ---- remote-mux-bridge：容器内伪 usbmuxd ----
//
// 监听 /var/run/usbmuxd-remote（unix socket），把本地 idevice*/usbmuxd 客户端的
// usbmux 协议字节流封装成隧道帧转发给助手；助手侧连到真实 muxer（AMDS TCP 27015
// 或系统 usbmuxd）。协议是纯透传：bridge 不解析 plist 消息，只搬运字节。
//
// usbmuxd 客户端每条连接先发版本协商，随后可能为 Listen/Connect 开多条设备流；
// 首版把「客户端的一条 unix 连接」映射为「隧道的一条 streamID」：
//   - 客户端 → bridge 字节 → MUX_DATA(stream) → 助手 → muxer
//   - muxer → 助手 → MUX_DATA(stream) → bridge → 客户端
//   - 任一侧 EOF → MUX_CLOSE(stream)
// 该映射要求助手对每条 stream 在 muxer 侧各开一条 TCP/unix 连接（工单参考实现同款）。

type bridgeEventKind uint8

const (
	bridgeEventOpen bridgeEventKind = iota + 1
	bridgeEventClose
)

type bridgeEvent struct {
	Type     bridgeEventKind
	StreamID uint32
}

type bridgeChunk struct {
	StreamID uint32
	Data     []byte
}

// remoteMuxBridge 伪 usbmuxd socket 服务端；生命周期绑定助手隧道。
type remoteMuxBridge struct {
	socketPath string

	mu       sync.Mutex
	listener net.Listener
	conns    map[uint32]*bridgeConn
	nextID   uint32
	closed   bool

	events   chan bridgeEvent
	dataOut  chan bridgeChunk
	eventsCh chan bridgeEvent // 对外只读视图
}

// bridgeConn 一条客户端（idevice* 进程）连接。
type bridgeConn struct {
	id   uint32
	rw   net.Conn
	conn *remoteMuxBridge
}

func newRemoteMuxBridge(socketPath string) *remoteMuxBridge {
	events := make(chan bridgeEvent, 16)
	return &remoteMuxBridge{
		socketPath: socketPath,
		conns:      make(map[uint32]*bridgeConn),
		nextID:     1,
		events:     events,
		eventsCh:   events,
		dataOut:    make(chan bridgeChunk, 64),
	}
}

func (b *remoteMuxBridge) Events() <-chan bridgeEvent  { return b.eventsCh }
func (b *remoteMuxBridge) DataOut() <-chan bridgeChunk { return b.dataOut }

// Start 监听伪 socket 并接受客户端连接。
// 陈旧 socket 文件先删除（容器重启后 /var/run tmpfs 已清空，防御性处理）。
func (b *remoteMuxBridge) Start() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("bridge closed")
	}
	if b.listener != nil {
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(b.socketPath), 0755); err != nil {
		return err
	}
	_ = os.Remove(b.socketPath)
	// 助手隧道对端可能尚未就绪，但 socket 必须先就位——idevice* 只认固定路径。
	listener, err := net.Listen("unix", b.socketPath)
	if err != nil {
		return err
	}
	// 权限放宽到组可写，容器内进程同 uid，默认 0755 即可。
	b.mu.Lock()
	b.listener = listener
	b.mu.Unlock()
	// 传参避免 acceptLoop 与 Close 并发读写 b.listener（-race 已证实）。
	go b.acceptLoop(listener)
	return nil
}

func (b *remoteMuxBridge) acceptLoop(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			conn.Close()
			return
		}
		id := b.nextID
		b.nextID++
		bc := &bridgeConn{id: id, rw: conn, conn: b}
		b.conns[id] = bc
		b.mu.Unlock()
		// 通知助手为该客户端连接在 muxer 侧开流。
		select {
		case b.events <- bridgeEvent{Type: bridgeEventOpen, StreamID: id}:
		default:
			go func() { b.events <- bridgeEvent{Type: bridgeEventOpen, StreamID: id} }()
		}
		go bc.pumpOut()
	}
}

// pumpOut 客户端 → 隧道：把客户端写的 usbmux 字节流推给 dataOut。
func (bc *bridgeConn) pumpOut() {
	defer bc.conn.closeStream(bc.id)
	buf := make([]byte, 32<<10)
	for {
		n, err := bc.rw.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			select {
			case bc.conn.dataOut <- bridgeChunk{StreamID: bc.id, Data: data}:
			case <-time.After(30 * time.Second):
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// WriteData 隧道 → 客户端：助手转发来的 muxer 响应写入对应客户端连接。
func (b *remoteMuxBridge) WriteData(streamID uint32, data []byte) bool {
	b.mu.Lock()
	bc := b.conns[streamID]
	b.mu.Unlock()
	if bc == nil {
		return true // 未知流：忽略（对端乱序关闭竞态）
	}
	bc.rw.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err := bc.rw.Write(data)
	bc.rw.SetWriteDeadline(time.Time{})
	return err == nil
}

// CloseStream 关闭一条流（助手侧或客户端侧发起）。
func (b *remoteMuxBridge) CloseStream(streamID uint32) bool {
	b.mu.Lock()
	bc := b.conns[streamID]
	delete(b.conns, streamID)
	b.mu.Unlock()
	if bc == nil {
		return true
	}
	_ = bc.rw.Close()
	select {
	case b.events <- bridgeEvent{Type: bridgeEventClose, StreamID: streamID}:
	default:
	}
	return true
}

func (b *remoteMuxBridge) closeStream(streamID uint32) {
	b.CloseStream(streamID)
}

// Close 停止监听并断开全部客户端连接；隧道关闭时由 WS handler 调用。
func (b *remoteMuxBridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	listener := b.listener
	b.listener = nil
	conns := make([]*bridgeConn, 0, len(b.conns))
	for _, bc := range b.conns {
		conns = append(conns, bc)
	}
	b.conns = make(map[uint32]*bridgeConn)
	b.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	for _, bc := range conns {
		_ = bc.rw.Close()
	}
	_ = os.Remove(b.socketPath)
	return nil
}

// waitForBridgeSocket 轮询等待伪 socket 就绪（与 waitForUnixSocketReady 一致语义）。
func waitForBridgeSocket(ctx context.Context, path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		conn, err := net.DialTimeout("unix", path, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
		if !sleepOrDone(ctx, 200*time.Millisecond) {
			return false
		}
	}
	return false
}

var _ = binary.BigEndian // 引用保持（帧编解码在 assistant_session.go）
var _ = io.EOF
