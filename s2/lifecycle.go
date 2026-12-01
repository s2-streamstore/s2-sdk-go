package s2

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
)

// errClientClosed is the cancellation cause of contexts bound to a closed
// client. It never reaches callers.
var errClientClosed = errors.New("s2: client closed")

// clientLifecycle tracks what a client must stop when it closes (spec C12):
// the contexts of its calls and sessions, and the connections it dialed.
type clientLifecycle struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	closed atomic.Bool

	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func newClientLifecycle() *clientLifecycle {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &clientLifecycle{ctx: ctx, cancel: cancel, conns: make(map[*trackedConn]struct{})}
}

// close aborts every bound context and closes every tracked connection,
// without waiting on network I/O. Later calls do nothing.
func (l *clientLifecycle) close() {
	if !l.closed.CompareAndSwap(false, true) {
		return
	}
	l.cancel(errClientClosed)
	l.mu.Lock()
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	for conn := range conns {
		_ = conn.Conn.Close()
	}
}

// bind returns ctx, also canceled when the client closes. release stops
// watching the client; call it once the call or session ends. A nil
// lifecycle binds nothing.
func (l *clientLifecycle) bind(ctx context.Context) (bound context.Context, release func(), err error) {
	if l == nil {
		return ctx, func() {}, nil
	}
	if l.closed.Load() {
		return nil, nil, &ClientClosedError{Message: "client closed"}
	}
	bound, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(l.ctx, func() { cancel(errClientClosed) })
	return bound, func() {
		stop()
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
		tracked := &trackedConn{Conn: conn, life: l}
		l.mu.Lock()
		if l.conns == nil {
			l.mu.Unlock()
			_ = conn.Close()
			return nil, &ClientClosedError{Message: "client closed"}
		}
		l.conns[tracked] = struct{}{}
		l.mu.Unlock()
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
