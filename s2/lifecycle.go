package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"weak"
)

// errClientClosed is the cancellation cause of contexts bound to a closed
// client. It never reaches callers.
var errClientClosed = errors.New("s2: client closed")

// clientLifecycle tracks what a client must stop when it closes (spec C12):
// the contexts of its calls and sessions, and the connections it dialed.
type clientLifecycle struct {
	closed atomic.Bool

	mu       sync.Mutex
	nextID   uint64
	contexts map[uint64]context.CancelCauseFunc
	conns    map[*trackedConn]struct{}
	// tlsConns are connections from a caller's TLS dialer, which can't be
	// wrapped: net/http needs the *tls.Conn to negotiate HTTP/2. Weak
	// pointers let closed ones be collected.
	tlsConns []weak.Pointer[tls.Conn]
}

func newClientLifecycle() *clientLifecycle {
	return &clientLifecycle{
		contexts: make(map[uint64]context.CancelCauseFunc),
		conns:    make(map[*trackedConn]struct{}),
	}
}

// close aborts every bound context and closes every tracked connection,
// without waiting on network I/O. Later calls do nothing. Contexts are
// canceled before connections close, so work that sees its connection close
// already sees the abort.
func (l *clientLifecycle) close() {
	l.mu.Lock()
	if l.closed.Load() {
		l.mu.Unlock()
		return
	}
	l.closed.Store(true)
	contexts, conns, tlsConns := l.contexts, l.conns, l.tlsConns
	l.contexts, l.conns, l.tlsConns = nil, nil, nil
	l.mu.Unlock()
	for _, cancel := range contexts {
		cancel(errClientClosed)
	}
	for conn := range conns {
		_ = conn.Conn.Close()
	}
	for _, ref := range tlsConns {
		if conn := ref.Value(); conn != nil {
			// Closing the socket, not the TLS conn, sends nothing.
			_ = conn.NetConn().Close()
		}
	}
}

// bind returns ctx, also canceled when the client closes. release stops
// watching the client; call it once the call or session ends. A nil
// lifecycle binds nothing.
func (l *clientLifecycle) bind(ctx context.Context) (context.Context, func(), error) {
	if l == nil {
		return ctx, func() {}, nil
	}
	bound, cancel := context.WithCancelCause(ctx)
	l.mu.Lock()
	if l.closed.Load() {
		l.mu.Unlock()
		cancel(errClientClosed)
		return nil, nil, &ClientClosedError{Message: "client closed"}
	}
	id := l.nextID
	l.nextID++
	l.contexts[id] = cancel
	l.mu.Unlock()
	return bound, func() {
		l.mu.Lock()
		delete(l.contexts, id)
		l.mu.Unlock()
		cancel(context.Canceled)
	}, nil
}

// closedBy reports whether ctx was canceled because the client closed, rather
// than by the caller.
func closedBy(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errClientClosed)
}

// abortCause is the cause for an AbortedError after ctx is done: the
// context's error, or nil when the client closed (spec C12).
func abortCause(ctx context.Context) error {
	if closedBy(ctx) {
		return nil
	}
	return ctx.Err()
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// trackDial wraps dial so that closing the client cancels the dial and closes
// the connection it made.
func (l *clientLifecycle) trackDial(dial dialFunc) dialFunc {
	return l.trackDialing(dial, false)
}

// trackTLSDial is trackDial for a caller's TLS dialer. A *tls.Conn it returns
// is tracked without being wrapped, since net/http needs the *tls.Conn to
// negotiate HTTP/2.
func (l *clientLifecycle) trackTLSDial(dial dialFunc) dialFunc {
	return l.trackDialing(dial, true)
}

func (l *clientLifecycle) trackDialing(dial dialFunc, keepTLS bool) dialFunc {
	if l == nil {
		return dial
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, release, err := l.bind(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.closed.Load() {
			_ = conn.Close()
			return nil, &ClientClosedError{Message: "client closed"}
		}
		if tlsConn, ok := conn.(*tls.Conn); ok && keepTLS {
			live := l.tlsConns[:0]
			for _, ref := range l.tlsConns {
				if ref.Value() != nil {
					live = append(live, ref)
				}
			}
			l.tlsConns = append(live, weak.Make(tlsConn))
			return tlsConn, nil
		}
		tracked := &trackedConn{Conn: conn, life: l}
		l.conns[tracked] = struct{}{}
		return tracked, nil
	}
}

type trackedConn struct {
	net.Conn
	life *clientLifecycle
}

func (c *trackedConn) Close() error {
	c.life.mu.Lock()
	delete(c.life.conns, c)
	c.life.mu.Unlock()
	return c.Conn.Close()
}
