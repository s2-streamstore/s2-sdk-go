package s2

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// Requests allowed to share one connection before another is opened
// (spec C13a).
const maxSessionsPerConnection = 50

// spreadTransport spreads requests across transports per origin (scheme,
// host, and port).
type spreadTransport struct {
	newTransport func() http.RoundTripper

	mu      sync.Mutex
	origins map[string][]*spreadEntry
}

type spreadEntry struct {
	rt http.RoundTripper

	mu           sync.Mutex
	sessions     int64
	poisoned     bool
	lastConn     net.Conn
	retiredConns map[net.Conn]struct{}
}

func (e *spreadEntry) noteConn(conn net.Conn) {
	if conn == nil {
		return
	}
	e.mu.Lock()
	if e.poisoned {
		if e.retiredConns == nil {
			e.retiredConns = make(map[net.Conn]struct{})
		}
		e.retiredConns[conn] = struct{}{}
	} else {
		e.lastConn = conn
	}
	e.mu.Unlock()
}

// release ends one session. Once a poisoned entry is out of the pool, its
// last session closes the retired connection immediately without waiting for
// the 90 s idle timeout (spec C13c).
func (e *spreadEntry) release(conn net.Conn) {
	e.mu.Lock()
	e.sessions--
	if conn != nil {
		if e.poisoned {
			if e.retiredConns == nil {
				e.retiredConns = make(map[net.Conn]struct{})
			}
			e.retiredConns[conn] = struct{}{}
		} else {
			e.lastConn = conn
		}
	}
	closeNow := e.sessions == 0 && e.poisoned
	var conns map[net.Conn]struct{}
	if closeNow {
		conns, e.retiredConns, e.lastConn = e.retiredConns, nil, nil
	}
	e.mu.Unlock()

	if closeNow {
		closeIdleConnections(e.rt)
		// If the request context was canceled before Body.Close, net/http's
		// HTTP/2 Body.Close can return before the stream is removed from the
		// conn, making CloseIdleConnections a no-op. Closing the tracked
		// sockets guarantees the retired connection closes now.
		for c := range conns {
			_ = c.Close()
		}
	}
}

func (e *spreadEntry) markPoisoned() {
	e.mu.Lock()
	e.poisoned = true
	if e.lastConn != nil {
		if e.retiredConns == nil {
			e.retiredConns = make(map[net.Conn]struct{})
		}
		e.retiredConns[e.lastConn] = struct{}{}
		e.lastConn = nil
	}
	idle := e.sessions == 0
	var conns map[net.Conn]struct{}
	if idle {
		conns, e.retiredConns = e.retiredConns, nil
	}
	e.mu.Unlock()

	closeIdleConnections(e.rt)
	for c := range conns {
		_ = c.Close()
	}
}

func newSpreadTransport(newTransport func() http.RoundTripper) *spreadTransport {
	return &spreadTransport{
		newTransport: newTransport,
		origins:      make(map[string][]*spreadEntry),
	}
}

func (t *spreadTransport) checkout(origin string) *spreadEntry {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, entry := range t.origins[origin] {
		entry.mu.Lock()
		if entry.sessions < maxSessionsPerConnection {
			entry.sessions++
			entry.mu.Unlock()
			return entry
		}
		entry.mu.Unlock()
	}
	entry := &spreadEntry{rt: t.newTransport(), sessions: 1}
	t.origins[origin] = append(t.origins[origin], entry)
	return entry
}

// poison removes the target from the pool while existing sessions keep it alive.
func (t *spreadTransport) poison(origin string, target *spreadEntry) {
	t.mu.Lock()
	entries := t.origins[origin]
	kept := entries[:0]
	removed := false
	for _, entry := range entries {
		if entry == target {
			removed = true
		} else {
			kept = append(kept, entry)
		}
	}
	t.origins[origin] = kept
	t.mu.Unlock()

	if removed {
		target.markPoisoned()
	}
}

// spreadOrigin returns the normalized origin key (scheme, lowercase host,
// non-default port) for pooling (spec C13).
func spreadOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

func (t *spreadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origin := spreadOrigin(req.URL)
	entry := t.checkout(origin)

	if capture, ok := req.Context().Value(poisonCaptureKey{}).(*poisonCapture); ok {
		capture.handle.Store(&poisonHandle{pool: t, origin: origin, entry: entry})
	}

	var connMu sync.Mutex
	var conn net.Conn
	traced := req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil {
				entry.noteConn(info.Conn)
				connMu.Lock()
				conn = info.Conn
				connMu.Unlock()
			}
		},
	}))

	resp, err := entry.rt.RoundTrip(traced)
	connMu.Lock()
	usedConn := conn
	connMu.Unlock()
	if err != nil {
		entry.release(usedConn)
		return nil, err
	}

	// A streaming response occupies the connection until its body is closed.
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, entry: entry, conn: usedConn}
	return resp, nil
}

func (t *spreadTransport) CloseIdleConnections() {
	t.mu.Lock()
	entries := make([]*spreadEntry, 0, len(t.origins))
	for _, originEntries := range t.origins {
		entries = append(entries, originEntries...)
	}
	t.mu.Unlock()

	for _, entry := range entries {
		closeIdleConnections(entry.rt)
	}
}

func closeIdleConnections(rt http.RoundTripper) {
	if closer, ok := rt.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// poisonHandle identifies the pooled entry that served a streaming response.
type poisonHandle struct {
	pool   *spreadTransport
	origin string
	entry  *spreadEntry
}

type poisonCaptureKey struct{}

func capturePoisonHandle(ctx context.Context) (context.Context, *poisonCapture) {
	capture := &poisonCapture{}
	return context.WithValue(ctx, poisonCaptureKey{}, capture), capture
}

type poisonCapture struct {
	handle atomic.Pointer[poisonHandle]
}

func (c *poisonCapture) poison() {
	if c == nil {
		return
	}
	if h := c.handle.Load(); h != nil {
		h.pool.poison(h.origin, h.entry)
	}
}

type releaseOnClose struct {
	io.ReadCloser
	entry *spreadEntry
	conn  net.Conn
	once  sync.Once
}

func (r *releaseOnClose) Close() error {
	// Close the stream before releasing so the connection is idle if this
	// was the last session on a poisoned entry.
	err := r.ReadCloser.Close()
	r.once.Do(func() { r.entry.release(r.conn) })
	return err
}
