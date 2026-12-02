package peerload

import (
	"context"
	"net"
	"sync"
)

const memoryBacklog = 1024

type memoryAddress struct{}

func (memoryAddress) Network() string { return "memory" }
func (memoryAddress) String() string  { return "memory" }

type bufferedConn struct {
	net.Conn
	mu        sync.Mutex
	pending   [][]byte
	wake      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newBufferedPipe() (clientSide, serverSide *bufferedConn) {
	first, second := net.Pipe()
	return newBufferedConn(first), newBufferedConn(second)
}

func newBufferedConn(inner net.Conn) *bufferedConn {
	conn := &bufferedConn{Conn: inner, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go conn.pump()
	return conn
}

func (c *bufferedConn) Write(data []byte) (int, error) {
	select {
	case <-c.done:
		return 0, net.ErrClosed
	default:
	}
	c.mu.Lock()
	c.pending = append(c.pending, append([]byte(nil), data...))
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return len(data), nil
}

func (c *bufferedConn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.Conn.Close()
}

func (c *bufferedConn) takePending() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil, false
	}
	chunk := c.pending[0]
	c.pending = c.pending[1:]
	return chunk, true
}

func (c *bufferedConn) pump() {
	for {
		select {
		case <-c.wake:
		case <-c.done:
			return
		}
		for {
			chunk, found := c.takePending()
			if !found {
				break
			}
			if _, err := c.Conn.Write(chunk); err != nil {
				return
			}
		}
	}
}

type memoryListener struct {
	incoming  chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newMemoryListener() *memoryListener {
	return &memoryListener{incoming: make(chan net.Conn, memoryBacklog), done: make(chan struct{})}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
		for {
			select {
			case conn := <-l.incoming:
				_ = conn.Close()
			default:
				return
			}
		}
	})
	return nil
}

func (l *memoryListener) Addr() net.Addr { return memoryAddress{} }

func (l *memoryListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	clientSide, serverSide := newBufferedPipe()
	select {
	case l.incoming <- serverSide:
		return clientSide, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = clientSide.Close()
	_ = serverSide.Close()
	return nil, net.ErrClosed
}
