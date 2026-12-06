package connector

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type BridgeEventKind uint8

const (
	BridgeEventOpen BridgeEventKind = iota + 1
	BridgeEventClose
)

type BridgeEvent struct {
	Type     BridgeEventKind
	StreamID uint32
}

type BridgeChunk struct {
	StreamID uint32
	Data     []byte
}

// Bridge listens on a local unix socket posing as usbmuxd and maps each client
// connection to a numbered tunnel stream.
type Bridge struct {
	socketPath string

	mu       sync.Mutex
	listener net.Listener
	conns    map[uint32]*bridgeConn
	nextID   uint32
	closed   bool

	done    chan struct{}
	events  chan BridgeEvent
	dataOut chan BridgeChunk
}

type bridgeConn struct {
	id     uint32
	rw     net.Conn
	bridge *Bridge
}

func NewBridge(socketPath string) *Bridge {
	return &Bridge{
		socketPath: socketPath,
		conns:      make(map[uint32]*bridgeConn),
		nextID:     1,
		done:       make(chan struct{}),
		events:     make(chan BridgeEvent, 32),
		dataOut:    make(chan BridgeChunk, 64),
	}
}

func (b *Bridge) Events() <-chan BridgeEvent  { return b.events }
func (b *Bridge) DataOut() <-chan BridgeChunk { return b.dataOut }
func (b *Bridge) Done() <-chan struct{}       { return b.done }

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

	if err := os.MkdirAll(filepath.Dir(b.socketPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(b.socketPath)
	listener, err := net.Listen("unix", b.socketPath)
	if err != nil {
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

		select {
		case b.events <- BridgeEvent{Type: BridgeEventOpen, StreamID: id}:
		case <-b.done:
			b.CloseStream(id)
			return
		}
		go bc.pumpOut()
	}
}

func (bc *bridgeConn) pumpOut() {
	defer bc.bridge.CloseStream(bc.id)
	buf := make([]byte, 32<<10)
	for {
		n, err := bc.rw.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			timer := time.NewTimer(30 * time.Second)
			select {
			case bc.bridge.dataOut <- BridgeChunk{StreamID: bc.id, Data: data}:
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

func (b *Bridge) CloseStream(streamID uint32) bool {
	b.mu.Lock()
	bc := b.conns[streamID]
	delete(b.conns, streamID)
	b.mu.Unlock()
	if bc == nil {
		return true
	}
	_ = bc.rw.Close()
	select {
	case b.events <- BridgeEvent{Type: BridgeEventClose, StreamID: streamID}:
	case <-b.done:
	default:
	}
	return true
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
