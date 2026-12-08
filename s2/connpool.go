package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

// Requests allowed to share one connection before another is opened
// (spec C13a).
const maxSessionsPerConnection = 50

// HTTP/2 connection preface and frame constants (RFC 9113).
const (
	http2ClientPrefaceLen = 24
	http2FrameHeaderLen   = 9
	http2FrameTypeSetting = 0x04
	http2FrameTypeGoAway  = 0x07
	http2FlagAck          = 0x01
)

// pooledConn is one pooled transport connection. h2ClientConn wraps a single
// HTTP/2 connection; roundTripperConn adapts fake RoundTrippers in unit tests.
type pooledConn interface {
	RoundTrip(*http.Request) (*http.Response, error)
	ReserveNewRequest() bool
	// closedOrClosing reports whether the connection has closed or received
	// GOAWAY. It reads the pool's own view of the socket instead of x/net's
	// ClientConn.State. State waits on the connection's write lock, which a
	// blocked write holds until the peer reads again or WriteByteTimeout
	// closes the socket.
	closedOrClosing() bool
	SetDoNotReuse()
	Close() error
}

// h2ClientConn adapts a single x/net/http2.ClientConn to pooledConn.
// Go 1.26's net/http.ClientConn does not expose Closing/GOAWAY state or
// initial SETTINGS observation and forces StrictMaxConcurrentRequests=true,
// which deadlocks cold-start bursts against low server stream limits.
type h2ClientConn struct {
	//nolint:staticcheck // net/http.ClientConn lacks Closing/seenSettings and forces StrictMaxConcurrentRequests=true
	cc  *http2.ClientConn
	h2c *h2Conn
}

func (c h2ClientConn) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.cc.RoundTrip(req)
}

func (c h2ClientConn) ReserveNewRequest() bool {
	return c.cc.ReserveNewRequest()
}

func (c h2ClientConn) closedOrClosing() bool {
	return c.h2c.closedSeen.Load() || c.h2c.goAwaySeen.Load()
}

func (c h2ClientConn) SetDoNotReuse() {
	c.cc.SetDoNotReuse()
}

func (c h2ClientConn) Close() error {
	return c.cc.Close()
}

type roundTripperConn struct {
	rt http.RoundTripper
}

func (c roundTripperConn) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.rt.RoundTrip(req)
}

func (c roundTripperConn) ReserveNewRequest() bool { return true }
func (c roundTripperConn) closedOrClosing() bool   { return false }
func (c roundTripperConn) SetDoNotReuse()          {}
func (c roundTripperConn) Close() error {
	closeIdleConnections(c.rt)
	return nil
}

// settingsWaiter signals once a newly dialed HTTP/2 connection has processed
// the server's initial SETTINGS frame (or closed).
type settingsWaiter struct {
	once sync.Once
	done chan struct{}
}

func newSettingsWaiter() *settingsWaiter {
	return &settingsWaiter{done: make(chan struct{})}
}

func (w *settingsWaiter) signal() {
	if w != nil {
		w.once.Do(func() { close(w.done) })
	}
}

// h2Conn wraps a dialed TCP or *tls.Conn passed to http2.Transport.NewClientConn.
// Because it sits above *tls.Conn, Write sees plaintext outbound HTTP/2 frames
// (signaling waiter on the 9-byte SETTINGS ACK flushed once readLoop applies
// the server's initial SETTINGS), Read sees plaintext inbound frames (notifying
// the pool immediately on GOAWAY on both Go 1.26 and Go 1.27+), and Close
// notifies the pool so idle-reaped or broken entries are removed immediately.
type h2Conn struct {
	net.Conn
	waiter     *settingsWaiter
	done       atomic.Bool
	goAwaySeen atomic.Bool
	closedSeen atomic.Bool

	mu          sync.Mutex
	skipBytes   int
	hdr         [http2FrameHeaderLen]byte
	hdrLen      int
	skipPayload int
	closed      bool
	onClose     func()
	closeOnce   sync.Once
	goAway      bool
	onGoAway    func()
	goAwayOnce  sync.Once

	inMu     sync.Mutex
	inHdr    [http2FrameHeaderLen]byte
	inHdrLen int
	inSkip   int
}

// h2TLSConn preserves tls.ConnectionState reporting for HTTPS connections
// without advertising TLS on plaintext h2c connections.
type h2TLSConn struct {
	*h2Conn
	tc *tls.Conn
}

func (c *h2TLSConn) ConnectionState() tls.ConnectionState {
	return c.tc.ConnectionState()
}

func (c *h2TLSConn) Close() error {
	c.notifyClose()
	// A tls.Conn.Close can hang if the peer is unresponsive; mirror net/http's
	// 250 ms fallback on the underlying socket.
	tm := time.AfterFunc(250*time.Millisecond, func() {
		if nc := c.tc.NetConn(); nc != nil {
			_ = nc.Close()
		}
	})
	defer tm.Stop()
	return c.tc.Close()
}

func wrapH2Conn(conn net.Conn, waiter *settingsWaiter) (*h2Conn, net.Conn) {
	base := &h2Conn{
		Conn:      conn,
		waiter:    waiter,
		skipBytes: http2ClientPrefaceLen,
	}
	if tc, ok := conn.(*tls.Conn); ok {
		return base, &h2TLSConn{h2Conn: base, tc: tc}
	}
	return base, base
}

func (c *h2Conn) setOnClose(fn func()) {
	c.mu.Lock()
	alreadyClosed := c.closed
	if !alreadyClosed {
		c.onClose = fn
	}
	c.mu.Unlock()
	if alreadyClosed {
		fn()
	}
}

func (c *h2Conn) notifyClose() {
	c.closeOnce.Do(func() {
		c.closedSeen.Store(true)
		c.done.Store(true)
		c.waiter.signal()
		c.mu.Lock()
		c.closed = true
		fn := c.onClose
		c.onClose = nil
		c.mu.Unlock()
		if fn != nil {
			fn()
		}
	})
}

func (c *h2Conn) setOnGoAway(fn func()) {
	c.mu.Lock()
	alreadyGoAway := c.goAway
	if !alreadyGoAway {
		c.onGoAway = fn
	}
	c.mu.Unlock()
	if alreadyGoAway {
		fn()
	}
}

func (c *h2Conn) notifyGoAway() {
	c.goAwayOnce.Do(func() {
		c.goAwaySeen.Store(true)
		c.mu.Lock()
		c.goAway = true
		fn := c.onGoAway
		c.onGoAway = nil
		c.mu.Unlock()
		if fn != nil {
			fn()
		}
	})
}

func (c *h2Conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && !c.goAwaySeen.Load() {
		c.scanInboundFrames(p[:n])
	}
	if err != nil {
		// HTTP/2 never sets a read deadline on the socket, so any read error
		// or EOF ends readLoop. Record it immediately so RoundTrip sees the
		// dead connection before cleanup closes the socket.
		c.closedSeen.Store(true)
	}
	return n, err
}

func (c *h2Conn) scanInboundFrames(data []byte) {
	c.inMu.Lock()
	if c.goAwaySeen.Load() {
		c.inMu.Unlock()
		return
	}
	sawGoAway := false
	for len(data) > 0 {
		if c.inSkip > 0 {
			drop := min(c.inSkip, len(data))
			c.inSkip -= drop
			data = data[drop:]
			continue
		}
		need := http2FrameHeaderLen - c.inHdrLen
		take := min(need, len(data))
		copy(c.inHdr[c.inHdrLen:], data[:take])
		c.inHdrLen += take
		data = data[take:]
		if c.inHdrLen < http2FrameHeaderLen {
			break
		}
		length := int(c.inHdr[0])<<16 | int(c.inHdr[1])<<8 | int(c.inHdr[2])
		frameType := c.inHdr[3]
		streamID := (uint32(c.inHdr[5])&0x7f)<<24 | uint32(c.inHdr[6])<<16 | uint32(c.inHdr[7])<<8 | uint32(c.inHdr[8])
		c.inHdrLen = 0
		if frameType == http2FrameTypeGoAway && streamID == 0 && length >= 8 {
			sawGoAway = true
			break
		}
		c.inSkip = length
	}
	c.inMu.Unlock()
	if sawGoAway {
		c.notifyGoAway()
	}
}

func (c *h2Conn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 && !c.done.Load() {
		c.scanFrames(p[:n])
	}
	return n, err
}

func (c *h2Conn) scanFrames(data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done.Load() {
		return
	}
	for len(data) > 0 {
		if c.skipBytes > 0 {
			drop := min(c.skipBytes, len(data))
			c.skipBytes -= drop
			data = data[drop:]
			continue
		}
		if c.skipPayload > 0 {
			drop := min(c.skipPayload, len(data))
			c.skipPayload -= drop
			data = data[drop:]
			continue
		}
		need := http2FrameHeaderLen - c.hdrLen
		take := min(need, len(data))
		copy(c.hdr[c.hdrLen:], data[:take])
		c.hdrLen += take
		data = data[take:]
		if c.hdrLen < http2FrameHeaderLen {
			return
		}
		length := int(c.hdr[0])<<16 | int(c.hdr[1])<<8 | int(c.hdr[2])
		frameType := c.hdr[3]
		flags := c.hdr[4]
		c.hdrLen = 0
		if frameType == http2FrameTypeSetting && flags&http2FlagAck != 0 && length == 0 {
			c.done.Store(true)
			c.waiter.signal()
			return
		}
		c.skipPayload = length
	}
}

func (c *h2Conn) Close() error {
	c.notifyClose()
	return c.Conn.Close()
}

// deadNotifierPool receives immediate MarkDead callbacks from http2 (for
// example when a server sends GOAWAY while streams are still active) so the
// pool stops routing new requests to that connection right away.
type deadNotifierPool struct {
	pool *spreadTransport
}

//nolint:staticcheck // implements http2.ClientConnPool for immediate GOAWAY eviction
func (p *deadNotifierPool) GetClientConn(*http.Request, string) (*http2.ClientConn, error) {
	return nil, errors.New("s2: unexpected GetClientConn")
}

//nolint:staticcheck // implements http2.ClientConnPool for immediate GOAWAY eviction
func (p *deadNotifierPool) MarkDead(cc *http2.ClientConn) {
	p.pool.evictByClientConn(cc)
}

type connLoc struct {
	origin string
	entry  *spreadEntry
}

// spreadTransport pools single HTTP/2 connections per origin (scheme, host,
// and port), limiting each connection to maxSessionsPerConnection concurrent
// requests clamped to the server's observed SETTINGS_MAX_CONCURRENT_STREAMS
// (spec C13, C13a).
type spreadTransport struct {
	// Exactly one of h2t or newTransport is set.
	//nolint:staticcheck // single-connection HTTP/2 framing with Closing/State and StrictMaxConcurrentStreams=false
	h2t          *http2.Transport
	h2cDial      dialFunc
	tlsDial      dialFunc
	newTransport func() http.RoundTripper

	mu      sync.Mutex
	origins map[string]*originPool
	//nolint:staticcheck // maps ClientConn back to its pool entry for O(1) MarkDead eviction
	byConn map[*http2.ClientConn]connLoc
}

type originPool struct {
	conns   []*spreadEntry
	dialing []*pendingDial
}

type pendingDial struct {
	// established closes once the socket is connected (TCP, and TLS on
	// https), before the server's HTTP/2 settings arrive.
	established chan struct{}
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int // guarded by spreadTransport.mu
	finished    bool
	canceled    bool
	// stale is set once a request timed out waiting for this dial's HTTP/2
	// settings, so no new request joins it (spec T7). Its other waiters
	// keep waiting, each within its own request timeout.
	stale bool
	entry *spreadEntry
	err   error
}

type spreadEntry struct {
	conn pooledConn

	mu       sync.Mutex
	sessions int64
	used     bool
	retired  bool
	evicted  bool
	closed   bool
	// idleSince is when the last completed session ended, or zero before first
	// use. Only consulted when sessions is 0.
	idleSince time.Time
}

func (e *spreadEntry) wasUsed() bool {
	e.mu.Lock()
	used := e.used
	e.mu.Unlock()
	return used
}

func (e *spreadEntry) wasRetired() bool {
	e.mu.Lock()
	retired := e.retired
	e.mu.Unlock()
	return retired
}

func (e *spreadEntry) wasEvicted() bool {
	e.mu.Lock()
	evicted := e.evicted
	e.mu.Unlock()
	return evicted
}

// release ends one session. Once a retired or evicted entry is out of the
// pool, its last session closes the connection immediately without waiting for
// the 90 s idle timeout (spec C13c).
func (e *spreadEntry) release() {
	e.releaseSession(true)
}

// releaseReservation rolls back a tentative tryReserve slot without refreshing
// an existing idleSince timestamp, so a failed checkout cannot reset the 90 s
// idle deadline.
func (e *spreadEntry) releaseReservation() {
	e.releaseSession(false)
}

func (e *spreadEntry) releaseSession(markIdle bool) {
	e.mu.Lock()
	e.sessions--
	if markIdle {
		if e.sessions == 0 {
			e.idleSince = time.Now()
		} else {
			// Clear any earlier idle timestamp so a later pre-send rollback on
			// a remaining session cannot restore a timestamp from before this
			// completed request.
			e.idleSince = time.Time{}
		}
	} else if e.sessions == 0 && e.used && e.idleSince.IsZero() {
		e.idleSince = time.Now()
	}
	closeNow := e.sessions == 0 && (e.retired || e.evicted) && !e.closed
	if closeNow {
		e.closed = true
	}
	e.mu.Unlock()

	if closeNow {
		_ = e.conn.Close()
	}
}

func (e *spreadEntry) markEvicted() {
	e.mu.Lock()
	e.evicted = true
	e.mu.Unlock()
}

func (e *spreadEntry) markRetired() {
	e.mu.Lock()
	e.retired = true
	e.mu.Unlock()
}

// closeIfIdle closes an already-evicted unusable entry if no session is using
// it, without marking it locally retired.
func (e *spreadEntry) closeIfIdle() {
	e.mu.Lock()
	closeNow := e.sessions == 0 && !e.closed
	if closeNow {
		e.closed = true
	}
	e.mu.Unlock()

	if closeNow {
		_ = e.conn.Close()
	}
}

func (e *spreadEntry) closeIfIdleAsync() {
	e.mu.Lock()
	closeNow := e.sessions == 0 && !e.closed
	if closeNow {
		e.closed = true
	}
	e.mu.Unlock()

	if closeNow {
		go func() { _ = e.conn.Close() }()
	}
}

func newH2PoolTransport(h2cDial, tlsDial dialFunc) *spreadTransport {
	t := &spreadTransport{
		h2cDial: h2cDial,
		tlsDial: tlsDial,
		origins: make(map[string]*originPool),
		//nolint:staticcheck // maps ClientConn back to its pool entry for O(1) MarkDead eviction
		byConn: make(map[*http2.ClientConn]connLoc),
	}
	// Receive windows keep x/net/http2's defaults (4 MiB per stream, 1 GiB
	// per connection) so paused read sessions cannot stall others (spec C13d).
	//nolint:staticcheck // net/http.ClientConn lacks Closing/seenSettings and forces StrictMaxConcurrentRequests=true
	t.h2t = &http2.Transport{
		AllowHTTP:                  true,
		MaxReadFrameSize:           http2MaxReadFrameSize,
		MaxHeaderListSize:          http2MaxHeaderListSize,
		ReadIdleTimeout:            http2ReadIdleTimeout,
		PingTimeout:                http2PingTimeout,
		WriteByteTimeout:           http2WriteByteTimeout,
		IdleConnTimeout:            http2IdleConnTimeout,
		StrictMaxConcurrentStreams: false,
		ConnPool:                   &deadNotifierPool{pool: t},
	}
	return t
}

func newSpreadTransport(newTransport func() http.RoundTripper) *spreadTransport {
	return &spreadTransport{
		newTransport: newTransport,
		origins:      make(map[string]*originPool),
	}
}

func (t *spreadTransport) dialRaw(ctx context.Context, scheme, addr string) (net.Conn, error) {
	if scheme == schemeHTTP {
		return t.h2cDial(ctx, "tcp", addr)
	}
	return t.tlsDial(ctx, "tcp", addr)
}

func (t *spreadTransport) tryReserve(origin string, entry *spreadEntry) (bool, bool, bool) {
	entry.mu.Lock()
	if entry.retired || entry.evicted || entry.closed || entry.sessions >= maxSessionsPerConnection {
		entry.mu.Unlock()
		return false, false, false
	}
	// Measured by the wall clock, like x/net's own idle check, so time asleep
	// counts. Also check the socket's closed/GOAWAY state before reserving:
	// x/net/http2 lets a never-used closed connection take a request so the
	// first caller sees an error, which we want to evict instead.
	idleTooLong := entry.sessions == 0 && !entry.idleSince.IsZero() &&
		time.Since(entry.idleSince.Round(0)) > http2IdleConnTimeout
	if idleTooLong || entry.conn.closedOrClosing() {
		entry.evicted = true
		entry.mu.Unlock()
		t.evict(origin, entry)
		entry.closeIfIdle()
		return false, false, false
	}
	wasIdle := entry.sessions == 0 && entry.used
	entry.sessions++
	entry.mu.Unlock()

	if !entry.conn.ReserveNewRequest() {
		// The connection is at the server's stream limit, too idle, or closing
		// (in which case its close or GOAWAY callback is about to evict it).
		entry.releaseReservation()
		if entry.conn.closedOrClosing() {
			t.evict(origin, entry)
			entry.closeIfIdle()
		}
		return false, false, false
	}

	entry.mu.Lock()
	reused := entry.used
	entry.used = true
	entry.mu.Unlock()
	return true, reused, wasIdle
}

func (t *spreadTransport) acquireMock(origin string) (*spreadEntry, bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	op := t.origins[origin]
	if op == nil {
		op = &originPool{}
		t.origins[origin] = op
	}
	for _, entry := range op.conns {
		entry.mu.Lock()
		if !entry.retired && !entry.closed && entry.sessions < maxSessionsPerConnection {
			wasIdle := entry.sessions == 0 && entry.used
			reused := entry.used
			entry.sessions++
			entry.used = true
			entry.mu.Unlock()
			return entry, reused, wasIdle
		}
		entry.mu.Unlock()
	}
	entry := &spreadEntry{
		conn:     roundTripperConn{rt: t.newTransport()},
		sessions: 1,
		used:     true,
	}
	op.conns = append(op.conns, entry)
	return entry, false, false
}

func hasNewCandidate(conns, tried []*spreadEntry) bool {
	for _, c := range conns {
		if !slices.Contains(tried, c) {
			return true
		}
	}
	return false
}

func (t *spreadTransport) acquire(ctx context.Context, scheme, origin, addr string) (*spreadEntry, bool, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, false, err
		}

		t.mu.Lock()
		var candidates []*spreadEntry
		if op := t.origins[origin]; op != nil && len(op.conns) > 0 {
			candidates = append(candidates, op.conns...)
		}
		t.mu.Unlock()

		for _, entry := range candidates {
			if ok, reused, wasIdle := t.tryReserve(origin, entry); ok {
				return entry, reused, wasIdle, nil
			}
		}

		t.mu.Lock()
		op := t.origins[origin]
		if op == nil {
			op = &originPool{}
			t.origins[origin] = op
		}
		if hasNewCandidate(op.conns, candidates) {
			t.mu.Unlock()
			continue
		}

		var dial *pendingDial
		for _, d := range op.dialing {
			if !d.canceled && !d.stale && d.waiters < maxSessionsPerConnection {
				d.waiters++
				dial = d
				break
			}
		}
		if dial == nil {
			dialCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			dial = &pendingDial{
				established: make(chan struct{}),
				done:        make(chan struct{}),
				cancel:      cancel,
				waiters:     1,
			}
			op.dialing = append(op.dialing, dial)
			go t.runDial(dialCtx, origin, scheme, addr, dial)
		}
		t.mu.Unlock()

		entry, reused, wasIdle, again, err := t.awaitDial(ctx, origin, dial)
		if !again {
			return entry, reused, wasIdle, err
		}
	}
}

// awaitDial waits for a dial the request joined. Once the socket is
// connected, the request timeout bounds the wait for the server's HTTP/2
// settings instead of the connection timeout (spec T7a, T7b), so a server
// slow to send them gets as long as it would to answer the request. It
// returns the reserved entry, whether it was reused, whether it was idle,
// and whether the caller should look for a connection again.
func (t *spreadTransport) awaitDial(ctx context.Context, origin string, dial *pendingDial) (*spreadEntry, bool, bool, bool, error) {
	established := dial.established
	for {
		select {
		case <-established:
			established = nil
			if rt := timerFrom(ctx); rt != nil {
				rt.connectionEstablished()
			}
		case <-dial.done:
			if err := ctx.Err(); err != nil {
				return nil, false, false, false, err
			}
			if dial.err != nil {
				return nil, false, false, false, dial.err
			}
			if dial.entry != nil {
				if ok, reused, wasIdle := t.tryReserve(origin, dial.entry); ok {
					return dial.entry, reused, wasIdle, false, nil
				}
				// Surface early death of a freshly dialed connection instead of
				// dialing in a tight loop, unless it was retired locally (for
				// example by CloseIdleConnections racing this waiter).
				if (dial.entry.conn.closedOrClosing() || dial.entry.wasEvicted()) && !dial.entry.wasUsed() && !dial.entry.wasRetired() {
					return nil, false, false, false, &ConnectionLostError{
						Message: "connection closed before request could be sent",
						unsent:  true,
					}
				}
			}
			return nil, false, false, true, nil
		case <-ctx.Done():
			timedOut := errors.Is(context.Cause(ctx), errRequestTimedOut)
			if timedOut && established == nil {
				// Like a connection a request timed out on, a socket whose
				// server sent no settings within a request timeout takes no
				// new requests: a retry dials afresh.
				t.mu.Lock()
				dial.stale = true
				t.mu.Unlock()
			}
			t.leaveDial(origin, dial)
			if timedOut {
				// The request has had no connection, so nothing was sent and
				// the failure is definite.
				return nil, false, false, false, &ConnectError{Message: "timed out waiting for HTTP/2 server settings", cause: context.DeadlineExceeded}
			}
			return nil, false, false, false, ctx.Err()
		}
	}
}

func wrapDialConnectErr(dialCtx context.Context, err error) error {
	if dialCtx.Err() != nil {
		return dialCtx.Err()
	}
	var s2Err S2Error
	if errors.As(err, &s2Err) {
		return err
	}
	return &ConnectError{Message: err.Error(), cause: err}
}

func (t *spreadTransport) runDial(dialCtx context.Context, origin, scheme, addr string, d *pendingDial) {
	defer d.cancel()

	rawConn, err := t.dialRaw(dialCtx, scheme, addr)
	if err != nil {
		t.finishDialError(origin, d, err)
		return
	}

	waiter := newSettingsWaiter()
	h2c, wrapped := wrapH2Conn(rawConn, waiter)
	//nolint:staticcheck // net/http.ClientConn lacks Closing/seenSettings and forces StrictMaxConcurrentRequests=true
	cc, err := t.h2t.NewClientConn(wrapped)
	if err != nil {
		_ = wrapped.Close()
		t.finishDialError(origin, d, wrapDialConnectErr(dialCtx, err))
		return
	}

	close(d.established)

	// Wait for the server's initial SETTINGS frame before exposing the
	// connection so ReserveNewRequest observes the server's real
	// SETTINGS_MAX_CONCURRENT_STREAMS on cold-start bursts (spec C13a). Each
	// waiting request's own timeout bounds this wait; the dial stops once
	// none is left.
	select {
	case <-waiter.done:
	case <-dialCtx.Done():
		_ = cc.Close()
		t.finishDialError(origin, d, dialCtx.Err())
		return
	}

	// Avoid cc.State() here: on Go 1.26 it acquires cc.wmu, which readLoop
	// still holds while flushing SETTINGS ACK or replying to a peer PING.
	if h2c.closedSeen.Load() || h2c.goAwaySeen.Load() {
		_ = cc.Close()
		t.finishDialError(origin, d, wrapDialConnectErr(dialCtx, errors.New("connection closed before HTTP/2 settings completed")))
		return
	}
	// Pre-publish, so nothing can call SetDoNotReuse concurrently with
	// CanTakeNewRequest (which checks cc.maxConcurrentStreams > 0 under cc.mu).
	if !cc.CanTakeNewRequest() {
		_ = cc.Close()
		t.finishDialError(origin, d, wrapDialConnectErr(dialCtx, errors.New("server advertised SETTINGS_MAX_CONCURRENT_STREAMS = 0")))
		return
	}

	entry := &spreadEntry{conn: h2ClientConn{cc: cc, h2c: h2c}}
	t.mu.Lock()
	d.finished = true
	t.removeDialLocked(origin, d)
	abandoned := d.canceled || d.waiters == 0
	if !abandoned {
		op := t.origins[origin]
		if op == nil {
			op = &originPool{}
			t.origins[origin] = op
		}
		op.conns = append(op.conns, entry)
		t.byConn[cc] = connLoc{origin: origin, entry: entry}
		d.entry = entry
	}
	t.mu.Unlock()

	if abandoned {
		_ = cc.Close()
		close(d.done)
		return
	}

	// Remove the entry from the pool as soon as the connection receives GOAWAY
	// or closes (90 s idle reaping, lost keep-alive ping, server EOF, or GOAWAY
	// drain). Watching inbound GOAWAY frames directly keeps Go 1.27's
	// transport_wrap.go aligned with Go 1.26's MarkDead behavior.
	h2c.setOnGoAway(func() {
		entry.conn.SetDoNotReuse()
		t.evict(origin, entry)
		entry.closeIfIdleAsync()
	})
	h2c.setOnClose(func() {
		t.evict(origin, entry)
	})
	// The entry is in the pool now, so a request may already be writing on
	// it: check the socket's state rather than x/net's.
	if entry.conn.closedOrClosing() {
		entry.conn.SetDoNotReuse()
		t.evict(origin, entry)
		if !h2c.closedSeen.Load() {
			entry.closeIfIdleAsync()
		}
	}
	close(d.done)
}

func (t *spreadTransport) finishDialError(origin string, d *pendingDial, err error) {
	t.mu.Lock()
	d.finished = true
	d.err = err
	t.removeDialLocked(origin, d)
	t.mu.Unlock()
	close(d.done)
}

func (t *spreadTransport) leaveDial(origin string, d *pendingDial) {
	t.mu.Lock()
	d.waiters--
	cancelNow := d.waiters == 0 && !d.finished
	if cancelNow {
		d.canceled = true
		t.removeDialLocked(origin, d)
	}
	t.mu.Unlock()
	if cancelNow {
		d.cancel()
	}
}

func (t *spreadTransport) removeDialLocked(origin string, target *pendingDial) {
	op := t.origins[origin]
	if op == nil {
		return
	}
	kept := op.dialing[:0]
	for _, d := range op.dialing {
		if d != target {
			kept = append(kept, d)
		}
	}
	clear(op.dialing[len(kept):])
	if len(op.conns) == 0 && len(kept) == 0 {
		delete(t.origins, origin)
	} else {
		op.dialing = kept
	}
}

func (t *spreadTransport) forgetConnLocked(entry *spreadEntry) {
	if hc, ok := entry.conn.(h2ClientConn); ok && t.byConn != nil {
		delete(t.byConn, hc.cc)
	}
}

// evict removes a dead, GOAWAY, or idle-closed entry from the pool without
// closing active sibling connections.
func (t *spreadTransport) evict(origin string, target *spreadEntry) {
	t.mu.Lock()
	t.evictLocked(origin, target)
	t.mu.Unlock()
	target.markEvicted()
}

func (t *spreadTransport) evictLocked(origin string, target *spreadEntry) {
	t.forgetConnLocked(target)
	op := t.origins[origin]
	if op == nil {
		return
	}
	kept := op.conns[:0]
	for _, entry := range op.conns {
		if entry != target {
			kept = append(kept, entry)
		}
	}
	clear(op.conns[len(kept):])
	if len(kept) == 0 && len(op.dialing) == 0 {
		delete(t.origins, origin)
	} else {
		op.conns = kept
	}
}

//nolint:staticcheck // called by http2.ClientConnPool.MarkDead
func (t *spreadTransport) evictByClientConn(cc *http2.ClientConn) {
	t.mu.Lock()
	loc, ok := t.byConn[cc]
	if ok {
		t.evictLocked(loc.origin, loc.entry)
	}
	t.mu.Unlock()
	// If the server sent GOAWAY on an idle connection without closing TCP,
	// close it asynchronously so readLoop does not block and the socket does
	// not linger until the 90 s idle timer fires.
	// x/net calls this from its read loop, so don't wait on State, which
	// takes the connection's write lock. Closing a closed connection again
	// does nothing.
	if ok {
		loc.entry.markEvicted()
		loc.entry.closeIfIdleAsync()
	}
}

// poison removes the target from the pool while existing sessions keep it alive.
func (t *spreadTransport) poison(origin string, target *spreadEntry) {
	target.markRetired()
	t.evict(origin, target)
	target.conn.SetDoNotReuse()
	target.closeIfIdle()
}

func (t *spreadTransport) entryCount(origin string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	op := t.origins[origin]
	if op == nil {
		return 0
	}
	return len(op.conns)
}

// spreadOrigin returns the normalized origin key (scheme, lowercase host,
// non-default port) for pooling (spec C13).
func spreadOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == schemeHTTPS && port == "443") || (scheme == schemeHTTP && port == "80") {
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

func dialTarget(u *url.URL) (string, string, string, error) {
	if u == nil {
		return "", "", "", fmt.Errorf("http: nil Request.URL")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case schemeHTTP, schemeHTTPS:
	default:
		return "", "", "", fmt.Errorf("http2: unsupported scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", "", fmt.Errorf("http: no Host in request URL")
	}
	port := u.Port()
	if port == "" {
		if scheme == schemeHTTPS {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme, spreadOrigin(u), net.JoinHostPort(host, port), nil
}

func (t *spreadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.newTransport != nil {
		return t.roundTripMock(req)
	}

	var rb *deferredCloseBody
	if req.Body != nil && req.Body != http.NoBody {
		rb = &deferredCloseBody{rc: req.Body, suppressClose: true}
	}
	fail := func(err error) (*http.Response, error) {
		if rb != nil {
			rb.closeNow()
		}
		return nil, err
	}

	scheme, origin, addr, err := dialTarget(req.URL)
	if err != nil {
		return fail(err)
	}

	trace := httptrace.ContextClientTrace(req.Context())
	if trace != nil && trace.GetConn != nil {
		trace.GetConn(addr)
	}

	const maxStaleRetries = 4
	for retries := 0; ; retries++ {
		if retries > 0 {
			// Nothing was written on the stale connection; reset requestTimer
			// back to connecting so connectionTimeout and failedConnecting
			// govern the redial (spec C13, T7a, T7b).
			if rt := timerFrom(req.Context()); rt != nil {
				rt.resetConnecting()
			}
		}

		entry, reused, wasIdle, err := t.acquire(req.Context(), scheme, origin, addr)
		if err != nil {
			return fail(err)
		}

		if capture, ok := req.Context().Value(poisonCaptureKey{}).(*poisonCapture); ok {
			capture.handle.Store(&poisonHandle{pool: t, origin: origin, entry: entry})
		}

		if trace != nil && trace.GotConn != nil {
			trace.GotConn(httptrace.GotConnInfo{
				Reused:  reused,
				WasIdle: wasIdle,
			})
		}

		var wroteHeaders atomic.Bool
		attemptCtx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			WroteHeaders: func() {
				wroteHeaders.Store(true)
				if rb != nil {
					rb.allowClose()
				}
			},
		})
		attemptReq := req.WithContext(attemptCtx)
		if rb != nil {
			attemptReq.Body = rb
		}

		resp, err := entry.conn.RoundTrip(attemptReq)
		if err == nil {
			if rb != nil {
				rb.allowClose()
			}
			// A streaming response occupies the connection until its body is closed.
			resp.Body = &releaseOnClose{ReadCloser: resp.Body, entry: entry}
			return resp, nil
		}

		sent := wroteHeaders.Load() || (rb != nil && rb.wasRead())
		if sent {
			entry.release()
		} else {
			entry.releaseReservation()
		}
		// x/net returns "http2: client conn not usable" before sending when the
		// connection can take no new stream right now: it is closing, out of
		// stream IDs, too idle (x/net then stops its idle timer, so nothing
		// else would close it), or full, since resets still in flight count
		// toward the server's stream limit. Only a connection with other
		// streams open can be full, so evict one without them; for a busy
		// one, retry and let ReserveNewRequest skip it while it stays full.
		notUsable := err.Error() == "http2: client conn not usable"
		connUnusable := entry.conn.closedOrClosing() || entry.wasRetired() || entry.wasEvicted() ||
			(notUsable && wasIdle)
		if connUnusable {
			t.evict(origin, entry)
			entry.closeIfIdle()
		}

		// If a connection rejected the request before any header or body bytes
		// left the SDK, recover transparently within the same attempt when
		// safe, or fail with a definite error so HasNoSideEffects holds
		// (spec C13, E3).
		preSend := !sent && req.Context().Err() == nil
		if preSend {
			canRetry := retries < maxStaleRetries &&
				((connUnusable && (reused || entry.wasRetired())) || notUsable ||
					(!connUnusable && reused && retries == 0))
			if canRetry {
				if rb != nil {
					rb.resetPendingClose()
				}
				continue
			}
			var s2Err S2Error
			if errors.As(err, &s2Err) {
				return fail(err)
			}
			return fail(&ConnectionLostError{Message: err.Error(), cause: err, unsent: true})
		}
		return fail(err)
	}
}

func (t *spreadTransport) roundTripMock(req *http.Request) (*http.Response, error) {
	origin := spreadOrigin(req.URL)
	entry, _, _ := t.acquireMock(origin)

	if capture, ok := req.Context().Value(poisonCaptureKey{}).(*poisonCapture); ok {
		capture.handle.Store(&poisonHandle{pool: t, origin: origin, entry: entry})
	}

	resp, err := entry.conn.RoundTrip(req)
	if err != nil {
		entry.release()
		return nil, err
	}

	// A streaming response occupies the connection until its body is closed.
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, entry: entry}
	return resp, nil
}

func (t *spreadTransport) CloseIdleConnections() {
	t.mu.Lock()
	var toClose []*spreadEntry
	for origin, op := range t.origins {
		kept := op.conns[:0]
		for _, entry := range op.conns {
			entry.mu.Lock()
			switch {
			case entry.closed:
				t.forgetConnLocked(entry)
			case entry.sessions == 0:
				entry.retired = true
				entry.closed = true
				t.forgetConnLocked(entry)
				toClose = append(toClose, entry)
			default:
				kept = append(kept, entry)
			}
			entry.mu.Unlock()
		}
		clear(op.conns[len(kept):])
		if len(kept) == 0 && len(op.dialing) == 0 {
			delete(t.origins, origin)
		} else {
			op.conns = kept
		}
	}
	t.mu.Unlock()

	for _, entry := range toClose {
		_ = entry.conn.Close()
	}
}

func closeIdleConnections(rt http.RoundTripper) {
	if closer, ok := rt.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// deferredCloseBody tracks whether any byte was read from a request body and
// defers http2's automatic Close on pre-send failure so a stale pooled
// connection can be retried transparently even when req.GetBody is nil.
// Once headers are written or the first Read starts, Close passes straight
// through so streaming bodies unblock immediately on abort.
type deferredCloseBody struct {
	rc      io.ReadCloser
	started atomic.Bool

	mu            sync.Mutex
	read          bool
	suppressClose bool
	closePending  bool
	closed        bool
}

func (b *deferredCloseBody) Read(p []byte) (int, error) {
	if !b.started.Load() {
		b.mu.Lock()
		b.read = true
		b.suppressClose = false
		b.started.Store(true)
		needClose := b.closePending && !b.closed
		if needClose {
			b.closed = true
		}
		b.mu.Unlock()
		if needClose {
			_ = b.rc.Close()
		}
	}
	return b.rc.Read(p)
}

func (b *deferredCloseBody) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	if b.suppressClose {
		b.closePending = true
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()
	return b.rc.Close()
}

func (b *deferredCloseBody) wasRead() bool {
	b.mu.Lock()
	r := b.read
	b.mu.Unlock()
	return r
}

func (b *deferredCloseBody) resetPendingClose() {
	b.mu.Lock()
	b.closePending = false
	b.mu.Unlock()
}

func (b *deferredCloseBody) allowClose() {
	b.mu.Lock()
	b.suppressClose = false
	needClose := b.closePending && !b.closed
	if needClose {
		b.closed = true
	}
	b.mu.Unlock()
	if needClose {
		_ = b.rc.Close()
	}
}

func (b *deferredCloseBody) closeNow() {
	b.mu.Lock()
	b.suppressClose = false
	needClose := !b.closed
	b.closed = true
	b.mu.Unlock()
	if needClose {
		_ = b.rc.Close()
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
	once  sync.Once
}

func (r *releaseOnClose) Close() error {
	// Close the stream before releasing so the connection is idle if this
	// was the last session on a retired entry.
	err := r.ReadCloser.Close()
	r.once.Do(func() { r.entry.release() })
	return err
}
