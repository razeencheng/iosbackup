package connector

import (
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type BridgeMessageKind uint8

const (
	BridgeMsgOpen BridgeMessageKind = iota + 1
	BridgeMsgData
	BridgeMsgClose
)

type BridgeMessage struct {
	Type     BridgeMessageKind
	StreamID uint32
	Data     []byte
}

// Bridge 监听本地伪 usbmuxd unix socket，将每条客户端连接映射为有序隧道流。
// 同一条流的 OPEN、DATA、CLOSE 经单一 outbound 通道顺序发出，避免乱序或丢失关闭。
type Bridge struct {
	socketPath string

	mu          sync.Mutex
	listener    net.Listener
	ownedSocket bool
	conns       map[uint32]*bridgeConn
	nextID      uint32
	closed      bool

	done     chan struct{}
	outbound chan BridgeMessage
}

type bridgeConn struct {
	id           uint32
	rw           net.Conn
	bridge       *Bridge
	remoteClosed atomic.Bool
}

func NewBridge(socketPath string) *Bridge {
	return &Bridge{
		socketPath: socketPath,
		conns:      make(map[uint32]*bridgeConn),
		nextID:     1,
		done:       make(chan struct{}),
		outbound:   make(chan BridgeMessage, 128),
	}
}

func (b *Bridge) Outbound() <-chan BridgeMessage { return b.outbound }
func (b *Bridge) Done() <-chan struct{}          { return b.done }

func (b *Bridge) Start() error {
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

	if err := prepareBridgeSocketPath(b.socketPath); err != nil {
		return err
	}
	listener, err := net.Listen("unix", b.socketPath)
	if err != nil {
		return err
	}
	if err := secureBridgeSocketFile(b.socketPath); err != nil {
		_ = listener.Close()
		_ = os.Remove(b.socketPath)
		return err
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = listener.Close()
		_ = os.Remove(b.socketPath)
		return fmt.Errorf("bridge closed")
	}
	b.listener = listener
	b.ownedSocket = true
	b.mu.Unlock()

	go b.acceptLoop(listener)
	return nil
}

func (b *Bridge) acceptLoop(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			_ = conn.Close()
			return
		}
		id := b.nextID
		b.nextID++
		bc := &bridgeConn{id: id, rw: conn, bridge: b}
		b.conns[id] = bc
		b.mu.Unlock()

		// 先把 OPEN 排进单一有序队列再启动 pumpOut，确保对端先看到 OPEN 再看到 DATA/CLOSE。
		select {
		case b.outbound <- BridgeMessage{Type: BridgeMsgOpen, StreamID: id}:
		case <-b.done:
			b.CloseRemoteStream(id)
			return
		}
		go bc.pumpOut()
	}
}

func (bc *bridgeConn) pumpOut() {
	defer func() {
		bc.bridge.removeConn(bc.id, bc)
		_ = bc.rw.Close()
		if !bc.remoteClosed.Load() {
			select {
			case bc.bridge.outbound <- BridgeMessage{Type: BridgeMsgClose, StreamID: bc.id}:
			case <-bc.bridge.done:
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := bc.rw.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			timer := time.NewTimer(30 * time.Second)
			select {
			case bc.bridge.outbound <- BridgeMessage{Type: BridgeMsgData, StreamID: bc.id, Data: data}:
				timer.Stop()
			case <-bc.bridge.done:
				timer.Stop()
				return
			case <-timer.C:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (b *Bridge) removeConn(streamID uint32, target *bridgeConn) {
	b.mu.Lock()
	if b.conns[streamID] == target {
		delete(b.conns, streamID)
	}
	b.mu.Unlock()
}

func (b *Bridge) WriteData(streamID uint32, data []byte) bool {
	b.mu.Lock()
	bc := b.conns[streamID]
	b.mu.Unlock()
	if bc == nil {
		return true
	}
	_ = bc.rw.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err := bc.rw.Write(data)
	_ = bc.rw.SetWriteDeadline(time.Time{})
	return err == nil
}

// CloseStream 由本侧主动关闭流（例如写本地 socket 失败），唤醒 pumpOut 并在其数据后可靠发送 CLOSE。
func (b *Bridge) CloseStream(streamID uint32) {
	b.mu.Lock()
	bc := b.conns[streamID]
	delete(b.conns, streamID)
	b.mu.Unlock()
	if bc == nil {
		return
	}
	_ = bc.rw.Close()
}

// CloseRemoteStream 由对端发来 MUX_CLOSE 时调用：关闭本地连接，不再向对端回发多余的 CLOSE。
func (b *Bridge) CloseRemoteStream(streamID uint32) {
	b.mu.Lock()
	bc := b.conns[streamID]
	delete(b.conns, streamID)
	b.mu.Unlock()
	if bc == nil {
		return
	}
	bc.remoteClosed.Store(true)
	_ = bc.rw.Close()
}

func (b *Bridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.done)
	listener := b.listener
	b.listener = nil
	ownedSocket := b.ownedSocket
	b.ownedSocket = false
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
	if ownedSocket {
		_ = os.Remove(b.socketPath)
	}
	return nil
}
