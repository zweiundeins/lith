package edge

import (
	"errors"
	"net"
	"sync"
	"time"
)

// boundChunk is how much of an answer BoundWrites gives one deadline: at
// 30 s, a client has to take about 2 KB a second.
const boundChunk = 64 << 10

// BoundWrites wraps the listener of an http.Server without a WriteTimeout,
// so that no answer waits for ever for a client that stopped reading: each
// 64 KiB written has timeout (30 s if 0) to go out, then the write fails and
// the server closes the connection. It covers what no handler can bound
// itself, such as the end of a response, and leaves large downloads the
// time they need, where a WriteTimeout would cut them, and streams too.
//
//	err := srv.Serve(edge.BoundWrites(ln, 0))
//
// A write deadline set through http.ResponseController, as every write of a
// lith stream has, goes before it until it is cleared. Wrap the plain
// listener, under TLS. Files go out without sendfile.
func BoundWrites(ln net.Listener, timeout time.Duration) net.Listener {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &boundListener{ln, timeout}
}

type boundListener struct {
	net.Listener
	timeout time.Duration
}

func (l *boundListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &boundConn{Conn: c, timeout: l.timeout}, nil
}

type boundConn struct {
	net.Conn
	timeout time.Duration

	mu  sync.Mutex
	set bool // the server or a handler has set the write deadline
}

func (c *boundConn) Write(p []byte) (n int, err error) {
	for {
		chunk := p[n:min(len(p), n+boundChunk)]
		if err := c.renew(); err != nil {
			return n, err
		}
		m, err := c.Conn.Write(chunk)
		if n += m; err != nil || n >= len(p) {
			return n, err
		}
	}
}

func (c *boundConn) renew() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set {
		return nil
	}
	return c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
}

// SetWriteDeadline is the connection's; the zero time gives the deadline
// back to Write.
func (c *boundConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set = !t.IsZero()
	if !c.set {
		t = time.Now().Add(c.timeout) // for a write under way
	}
	return c.Conn.SetWriteDeadline(t)
}

func (c *boundConn) SetDeadline(t time.Time) error {
	return errors.Join(c.Conn.SetReadDeadline(t), c.SetWriteDeadline(t))
}

// CloseWrite is what net/http ends a refused request with, so that the
// client reads the answer.
func (c *boundConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return nil
}
