package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

type idleCountingRoundTripper struct {
	idleCloses atomic.Int32
}

func (rt *idleCountingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func (rt *idleCountingRoundTripper) CloseIdleConnections() {
	rt.idleCloses.Add(1)
}

// spec: r1 C13c
func TestSpreadTransportClosesPoisonedEntryWhenLastSessionEnds(t *testing.T) {
	rt := &idleCountingRoundTripper{}
	pool := newSpreadTransport(func() http.RoundTripper { return rt })

	req, err := http.NewRequest(http.MethodGet, "https://example.com/records", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, capture := capturePoisonHandle(req.Context())
	first, err := pool.RoundTrip(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	second, err := pool.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}

	// Poisoning while streams are open cannot close the connection yet.
	capture.poison()
	before := rt.idleCloses.Load()

	first.Body.Close()
	if got := rt.idleCloses.Load(); got != before {
		t.Fatalf("closed idle connections with a session still open (%d -> %d)", before, got)
	}
	second.Body.Close()
	if got := rt.idleCloses.Load(); got != before+1 {
		t.Fatalf("expected idle connections closed once the last session ended, got %d -> %d", before, got)
	}
	second.Body.Close()
	if got := rt.idleCloses.Load(); got != before+1 {
		t.Fatalf("repeated body close released the session again (%d)", got)
	}
}

// spec: r1 C13a
func TestSpreadTransportOpensAConnectionPer50Requests(t *testing.T) {
	var transports atomic.Int32
	pool := newSpreadTransport(func() http.RoundTripper {
		transports.Add(1)
		return &idleCountingRoundTripper{}
	})
	req, err := http.NewRequest(http.MethodGet, "https://example.com/records", nil)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []io.Closer
	open := func() {
		resp, err := pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, resp.Body)
	}
	for range 50 {
		open()
	}
	if got := transports.Load(); got != 1 {
		t.Fatalf("50 requests used %d connections, want 1", got)
	}
	open()
	if got := transports.Load(); got != 2 {
		t.Fatalf("the 51st request used %d connections, want 2", got)
	}
	// With both connections full, a freed slot is reused before opening
	// another.
	for range 49 {
		open()
	}
	_ = bodies[0].Close()
	open()
	if got := transports.Load(); got != 2 {
		t.Fatalf("a request after a slot freed used %d connections, want 2", got)
	}
	for _, body := range bodies {
		_ = body.Close()
	}
}

// Retiring a connection takes only that connection out of the pool; its
// siblings for the same host keep serving requests.
//
// spec: r1 C13
func TestSpreadTransportRetiresOnlyTheTargetConnection(t *testing.T) {
	var transports []*idleCountingRoundTripper
	pool := newSpreadTransport(func() http.RoundTripper {
		rt := &idleCountingRoundTripper{}
		transports = append(transports, rt)
		return rt
	})
	var bodies []io.Closer
	open := func(host string) *spreadEntry {
		t.Helper()
		ctx, capture := capturePoisonHandle(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/records", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, resp.Body)
		return capture.handle.Load().entry
	}

	retired := open("a.test")
	for range maxSessionsPerConnection - 1 {
		open("a.test")
	}
	sibling := open("a.test")
	if other := open("b.test"); other == retired || other == sibling {
		t.Fatal("a request to another host reused a connection of a.test")
	}
	if len(transports) != 3 {
		t.Fatalf("opened %d connections, want 3", len(transports))
	}

	pool.poison("https://a.test", retired)
	if got := open("a.test"); got != sibling {
		t.Fatal("a request after retiring one connection did not use its sibling")
	}
	if len(transports) != 3 {
		t.Fatalf("retiring one connection opened another; %d connections, want 3", len(transports))
	}
	for _, body := range bodies {
		_ = body.Close()
	}
	if transports[0].idleCloses.Load() == 0 {
		t.Fatal("the retired connection was not closed")
	}
	if got := transports[1].idleCloses.Load(); got != 0 {
		t.Fatalf("the sibling connection was closed %d times", got)
	}
}

// Connections are pooled per origin, so http and https requests to the same
// host and port never share one.
//
// spec: r1 C13
func TestSpreadTransportPoolsPerScheme(t *testing.T) {
	var transports atomic.Int32
	pool := newSpreadTransport(func() http.RoundTripper {
		transports.Add(1)
		return &idleCountingRoundTripper{}
	})
	for _, url := range []string{"https://a.test:8443/records", "http://a.test:8443/records"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
	}
	if got := transports.Load(); got != 2 {
		t.Fatalf("http and https requests to one host and port used %d connections, want 2", got)
	}
	// Equivalent origins (case and default port) share one pool entry.
	for _, rawURL := range []string{"https://A.TEST:443/records", "https://a.test/records"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
	}
	if got := transports.Load(); got != 3 {
		t.Fatalf("equivalent origins with different casing or default port used %d connections, want 3", got)
	}
}

// pipeH2 serves h2c over net.Pipe so tests can run the SDK's streaming
// transport inside a synctest bubble, where time is fake.
type pipeH2 struct {
	t       *testing.T
	rt      *spreadTransport
	srv     *http.Server
	ln      *pipeListener
	muted   atomic.Bool
	dials   atomic.Int32
	closeCh chan struct{} // closed when the client closes its connection
}

type pipeListener struct {
	conns  chan net.Conn
	done   chan struct{}
	closer sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closer.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// mutableConn is the server's end. Once muted, it drops what it reads and
// writes, so the client sees a peer that has gone silent.
type mutableConn struct {
	net.Conn
	muted *atomic.Bool
}

func (c *mutableConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || !c.muted.Load() {
			return n, err
		}
	}
}

func (c *mutableConn) Write(p []byte) (int, error) {
	if c.muted.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

type closeNotifyConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeNotifyConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// newPipeH2 must be called inside a synctest bubble.
func newPipeH2(t *testing.T, handler http.HandlerFunc) *pipeH2 {
	h := &pipeH2{
		t:       t,
		ln:      &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})},
		closeCh: make(chan struct{}),
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	h.srv = &http.Server{Handler: handler, Protocols: protocols}
	go func() { _ = h.srv.Serve(h.ln) }()

	h.rt = newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
	h.rt.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		// Every request must share one connection, since the tests check
		// what one connection does.
		if h.dials.Add(1) > 1 {
			return nil, errors.New("unexpected second dial")
		}
		client, server := net.Pipe()
		select {
		case h.ln.conns <- &mutableConn{Conn: server, muted: &h.muted}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &closeNotifyConn{Conn: client, closed: h.closeCh}, nil
	}
	return h
}

func (h *pipeH2) get(ctx context.Context) *http.Response {
	h.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://pipe/", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.rt.RoundTrip(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func (h *pipeH2) close() {
	h.rt.CloseIdleConnections()
	_ = h.srv.Close()
}

// spec: r1 C13b
func TestStreamingTransportDropsConnectionWhenPingGoesUnanswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPipeH2(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		defer h.close()

		resp := h.get(context.Background())
		defer resp.Body.Close()
		synctest.Wait()
		h.muted.Store(true)
		start := time.Now()
		_, err := io.ReadAll(resp.Body)
		if err == nil {
			t.Fatal("expected the response body to fail once the peer went silent")
		}
		// A PING after 20 s without frames, then 10 s for its ack.
		if elapsed := time.Since(start); elapsed != 30*time.Second {
			t.Fatalf("connection dropped after %v, want 30s", elapsed)
		}
	})
}

// spec: r1 C13c
func TestStreamingTransportClosesConnectionIdleFor90s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPipeH2(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})
		defer h.close()

		resp := h.get(context.Background())
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		start := time.Now()
		<-h.closeCh
		if elapsed := time.Since(start); elapsed != 90*time.Second {
			t.Fatalf("idle connection closed after %v, want 90s", elapsed)
		}
		synctest.Wait()
		if got := h.rt.entryCount("http://pipe"); got != 0 {
			t.Fatalf("idle connection still retained in pool (%d entries)", got)
		}
	})
}

// spec: r1 C13d
func TestStreamingTransportPausedStreamsDoNotStallOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const streamWindow = 4 << 20
		h := newPipeH2(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("small") {
				_, _ = w.Write([]byte("ok"))
				return
			}
			// Fill the stream's whole receive window, which the client
			// never reads.
			_, _ = w.Write(make([]byte, streamWindow))
			<-r.Context().Done()
		})
		defer h.close()

		// Two paused streams hold more than one stream window, so a
		// connection window sized for a single stream would stall the third
		// request.
		var paused []*http.Response
		for range 2 {
			paused = append(paused, h.get(context.Background()))
		}
		synctest.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://pipe/?small", nil)
		resp, err := h.rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("request alongside paused streams: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "ok" {
			t.Fatalf("got %q, %v, want ok", body, err)
		}
		for _, p := range paused {
			p.Body.Close()
		}
	})
}

// When the server advertises SETTINGS_MAX_CONCURRENT_STREAMS lower than 50,
// the pool clamps each connection to that limit, opens a sibling connection
// without waiting on active streams, retires only the target connection, and
// prunes the sibling after 90 s idle.
//
// spec: r1 C13, C13a, C13c
func TestStreamingTransportClampsToServerMaxConcurrentStreamsAndIsolatesSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}),
			Protocols: protocols,
			HTTP2:     &http.HTTP2Config{MaxConcurrentStreams: 2},
		}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()

		var dials atomic.Int32
		var closeChMu sync.Mutex
		var closeChs []chan struct{}
		pool := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
		defer pool.CloseIdleConnections()
		pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			client, server := net.Pipe()
			closed := make(chan struct{})
			closeChMu.Lock()
			closeChs = append(closeChs, closed)
			closeChMu.Unlock()
			select {
			case ln.conns <- server:
			case <-ctx.Done():
				_ = client.Close()
				_ = server.Close()
				return nil, ctx.Err()
			}
			return &closeNotifyConn{Conn: client, closed: closed}, nil
		}

		type openedStream struct {
			resp   *http.Response
			cap    *poisonCapture
			cancel context.CancelFunc
		}
		open := func(ctx context.Context) (openedStream, error) {
			streamCtx, cancel := context.WithCancel(ctx)
			reqCtx, capture := capturePoisonHandle(streamCtx)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://pipe/", nil)
			if err != nil {
				cancel()
				return openedStream{}, err
			}
			resp, err := pool.RoundTrip(req)
			if err != nil {
				cancel()
				return openedStream{}, err
			}
			return openedStream{resp: resp, cap: capture, cancel: cancel}, nil
		}

		// Launch a cold-start concurrent burst of 3 streams against limit 2:
		// 2 must share connection 1 and the 3rd must open connection 2 without
		// deadlocking or blocking on streams 1 and 2.
		burstCtx, burstCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer burstCancel()
		opened := make([]openedStream, 3)
		errs := make([]error, 3)
		var wg sync.WaitGroup
		for i := range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				opened[i], errs[i] = open(burstCtx)
			}()
		}
		wg.Wait()
		for i := range 3 {
			if errs[i] != nil {
				t.Fatalf("burst stream %d: %v", i, errs[i])
			}
			defer opened[i].cancel()
			defer opened[i].resp.Body.Close()
		}
		synctest.Wait()
		if got := dials.Load(); got != 2 {
			t.Fatalf("3 concurrent streams against limit 2 dialed %d connections, want 2", got)
		}

		// Partition the 3 streams by their pooled entry: one entry carries 2
		// streams (full) and the sibling carries 1 stream (spare slot).
		byEntry := make(map[*spreadEntry][]openedStream)
		for _, s := range opened {
			e := s.cap.handle.Load().entry
			byEntry[e] = append(byEntry[e], s)
		}
		var fullStreams, siblingStreams []openedStream
		for _, group := range byEntry {
			switch len(group) {
			case 2:
				fullStreams = group
			case 1:
				siblingStreams = group
			}
		}
		if len(fullStreams) != 2 || len(siblingStreams) != 1 {
			t.Fatalf("expected 2 streams on one connection and 1 on the sibling, got %d groups", len(byEntry))
		}

		// Retiring the full connection leaves its sibling in the pool to serve
		// a 4th stream without dialing a 3rd connection.
		fullStreams[0].cap.poison()
		s4, err := open(burstCtx)
		if err != nil {
			t.Fatalf("4th stream: %v", err)
		}
		defer s4.cancel()
		defer s4.resp.Body.Close()
		synctest.Wait()
		if got := dials.Load(); got != 2 {
			t.Fatalf("4th stream after retiring conn 1 dialed %d connections, want 2", got)
		}

		closeChMu.Lock()
		conn1Closed := closeChs[0]
		conn2Closed := closeChs[1]
		closeChMu.Unlock()

		// Closing the first stream on the retired connection keeps it open
		// while its second stream is still active.
		_ = fullStreams[0].resp.Body.Close()
		synctest.Wait()
		select {
		case <-conn1Closed:
			t.Fatal("retired connection closed with a second stream still open")
		default:
		}

		// Cancel the last stream's context before closing its body: the retired
		// connection must still close immediately without touching the sibling.
		retireStart := time.Now()
		fullStreams[1].cancel()
		synctest.Wait()
		_ = fullStreams[1].resp.Body.Close()
		<-conn1Closed
		if elapsed := time.Since(retireStart); elapsed != 0 {
			t.Fatalf("retired connection closed after %v, want immediately", elapsed)
		}
		select {
		case <-conn2Closed:
			t.Fatal("retiring one connection also closed its sibling")
		default:
		}

		// The sibling connection closes and is removed from the pool after 90 s idle.
		_ = siblingStreams[0].resp.Body.Close()
		_ = s4.resp.Body.Close()
		synctest.Wait()
		idleStart := time.Now()
		<-conn2Closed
		if elapsed := time.Since(idleStart); elapsed != 90*time.Second {
			t.Fatalf("sibling connection closed after %v idle, want 90s", elapsed)
		}
		synctest.Wait()
		if got := pool.entryCount("http://pipe"); got != 0 {
			t.Fatalf("pool retained %d entries after idle reaping, want 0", got)
		}
	})
}

// When a connection breaks while a streaming request body is blocked in Read
// before response headers arrive, RoundTrip must close the request body and
// return immediately instead of waiting for RequestTimeout.
//
// spec: r1 C13, T9
func TestStreamingTransportUnblocksStreamingBodyWhenAbortedBeforeHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		var serverConnMu sync.Mutex
		var serverConn net.Conn
		gotChunk := make(chan struct{})
		srv := &http.Server{
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				var buf [1]byte
				if _, err := r.Body.Read(buf[:]); err == nil {
					close(gotChunk)
				}
				// Drop the connection before writing response headers.
				serverConnMu.Lock()
				c := serverConn
				serverConnMu.Unlock()
				if c != nil {
					_ = c.Close()
				}
			}),
			Protocols: protocols,
		}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()

		pool := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
		defer pool.CloseIdleConnections()
		pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			client, server := net.Pipe()
			serverConnMu.Lock()
			serverConn = server
			serverConnMu.Unlock()
			select {
			case ln.conns <- server:
			case <-ctx.Done():
				_ = client.Close()
				_ = server.Close()
				return nil, ctx.Err()
			}
			return client, nil
		}

		pr, pw := io.Pipe()
		defer pw.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://pipe/", pr)
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			resp, err := pool.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			done <- err
		}()
		waited := false
		defer func() {
			if !waited {
				cancel()
				_ = pw.Close()
				<-done
			}
		}()

		// Send one byte so headers are written and the next Read blocks waiting
		// on pw, matching an AppendSession waiting between batches.
		if _, err := pw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		<-gotChunk
		start := time.Now()
		err = <-done
		waited = true
		if err == nil {
			t.Fatal("expected RoundTrip to fail after peer closed connection")
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("RoundTrip returned after %v, want immediately", elapsed)
		}
		if _, werr := pw.Write([]byte("y")); !errors.Is(werr, io.ErrClosedPipe) {
			t.Fatalf("expected request body pipe closed on abort, got %v", werr)
		}
	})
}

// Server GOAWAY evicts the connection immediately even while active streams
// are still draining.
//
// spec: r1 C13
func TestStreamingTransportEvictsOnGoAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		newServer := func(release <-chan struct{}) (*http.Server, *pipeListener) {
			ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					select {
					case <-release:
						_, _ = w.Write([]byte("done"))
					case <-r.Context().Done():
					}
				}),
				Protocols: protocols,
			}
			go func() { _ = srv.Serve(ln) }()
			return srv, ln
		}

		release1 := make(chan struct{})
		release2 := make(chan struct{})
		srv1, ln1 := newServer(release1)
		srv2, ln2 := newServer(release2)
		defer func() {
			_ = srv1.Close()
			_ = srv2.Close()
		}()

		var dials atomic.Int32
		conn1Closed := make(chan struct{})
		pool := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
		defer pool.CloseIdleConnections()
		pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			n := dials.Add(1)
			client, server := net.Pipe()
			target := ln2
			ret := client
			if n == 1 {
				target = ln1
				ret = &closeNotifyConn{Conn: client, closed: conn1Closed}
			}
			select {
			case target.conns <- server:
			case <-ctx.Done():
				_ = client.Close()
				_ = server.Close()
				return nil, ctx.Err()
			}
			return ret, nil
		}

		req1, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://pipe/", nil)
		resp1, err := pool.RoundTrip(req1)
		if err != nil {
			t.Fatalf("stream 1: %v", err)
		}
		defer resp1.Body.Close()
		synctest.Wait()

		// Graceful shutdown sends GOAWAY while stream 1 is still active.
		shutdownDone := make(chan struct{})
		go func() {
			_ = srv1.Shutdown(context.Background())
			close(shutdownDone)
		}()
		defer func() {
			_ = srv1.Close()
			<-shutdownDone
		}()
		synctest.Wait()
		if got := pool.entryCount("http://pipe"); got != 0 {
			t.Fatalf("GOAWAY connection still pooled (%d entries), want 0", got)
		}

		// New requests dial a fresh connection without waiting on stream 1.
		close(release2)
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, "http://pipe/", nil)
		resp2, err := pool.RoundTrip(req2)
		if err != nil {
			t.Fatalf("stream 2 after GOAWAY: %v", err)
		}
		body2, err := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if err != nil || string(body2) != "done" {
			t.Fatalf("stream 2 body = %q, %v; want done", body2, err)
		}
		if got := dials.Load(); got != 2 {
			t.Fatalf("dials = %d, want 2", got)
		}

		// Stream 1 completes cleanly on conn 1, which then closes immediately.
		close(release1)
		body1, err := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if err != nil || string(body1) != "done" {
			t.Fatalf("stream 1 body = %q, %v; want done", body1, err)
		}
		<-conn1Closed
		<-shutdownDone
	})
}

// When a reused connection breaks after checkout but before headers or body
// bytes leave the SDK, the pool retries transparently with the unread body
// (even with GetBody == nil) and resets requestTimer back to connecting so
// connectionTimeout governs the redial.
//
// spec: r1 C13, T7a, T7b
func TestStreamingTransportRetriesPreSendFailureWithRequestTimerAndUnreadBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		var lastBodyMu sync.Mutex
		var lastBody string
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				lastBodyMu.Lock()
				lastBody = string(b)
				lastBodyMu.Unlock()
				_, _ = w.Write([]byte("ok"))
			}),
			Protocols: protocols,
		}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()

		var dials atomic.Int32
		pool := newStreamingTransport(500*time.Millisecond, nil, proxyConfig{}, nil).(*spreadTransport)
		defer pool.CloseIdleConnections()
		pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			if dials.Add(1) == 2 {
				// Longer than requestTimeout (50 ms), shorter than
				// connectionTimeout (500 ms): succeeds only if resetConnecting
				// restored connectionTimeout for the redial.
				select {
				case <-time.After(150 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			client, server := net.Pipe()
			select {
			case ln.conns <- server:
			case <-ctx.Done():
				_ = client.Close()
				_ = server.Close()
				return nil, ctx.Err()
			}
			return client, nil
		}

		// Warm the pool with connection 1.
		req1, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://pipe/", strings.NewReader("first"))
		resp1, err := pool.RoundTrip(req1)
		if err != nil {
			t.Fatalf("first request: %v", err)
		}
		_, _ = io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if got := dials.Load(); got != 1 {
			t.Fatalf("dials after warmup = %d, want 1", got)
		}

		// On the second request, close connection 1 inside GotConn (after
		// ReserveNewRequest succeeded, before http2 writes headers) so the
		// pool must transparently redial with the unread body under
		// connectionTimeout.
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		reqCtx, stop := timeRequest(ctx, cancel, 50*time.Millisecond, 500*time.Millisecond)
		defer stop()
		var gotConnCount atomic.Int32
		reqCtx = httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) {
				if gotConnCount.Add(1) == 1 {
					pool.mu.Lock()
					var target *spreadEntry
					if op := pool.origins["http://pipe"]; op != nil && len(op.conns) > 0 {
						target = op.conns[0]
					}
					pool.mu.Unlock()
					if target != nil {
						_ = target.conn.Close()
					}
				}
			},
		})
		bodyReader := &closeFailingReader{r: strings.NewReader("second")}
		req2, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://pipe/", bodyReader)
		req2.GetBody = nil
		resp2, err := pool.RoundTrip(req2)
		if err != nil {
			t.Fatalf("second request failed despite pre-send stale retry: %v", err)
		}
		got, err := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if err != nil || string(got) != "ok" {
			t.Fatalf("response = %q, %v; want ok", got, err)
		}
		if got := dials.Load(); got != 2 {
			t.Fatalf("dials after stale pre-send retry = %d, want 2", got)
		}
		lastBodyMu.Lock()
		body := lastBody
		lastBodyMu.Unlock()
		if body != "second" {
			t.Fatalf("server received body %q, want %q", body, "second")
		}
		if !bodyReader.closed.Load() {
			t.Fatal("request body was not closed after retry succeeded")
		}
	})
}

type closeFailingReader struct {
	r      io.Reader
	closed atomic.Bool
}

func (c *closeFailingReader) Read(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	return c.r.Read(p)
}

func (c *closeFailingReader) Close() error {
	c.closed.Store(true)
	return nil
}

// An HTTP/2 REFUSED_STREAM reset guarantees the server did not process the
// request, so unary Append under AppendRetryPolicyNoSideEffects retries without
// tainting a later 412 with IndefiniteAppendError.
//
// spec: r1 E3, E4d, E5, T2c
func TestRefusedStreamIsDefiniteAndRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		var wg sync.WaitGroup
		var connsMu sync.Mutex
		var serverConns []net.Conn

		client, err := New("test-token", &ClientOptions{
			Endpoints: &Endpoints{
				Account: "http://pipe",
				Basin:   "http://pipe",
			},
			RetryConfig: &RetryConfig{
				MaxAttempts:       2,
				MinBaseDelay:      Ptr(time.Millisecond),
				MaxBaseDelay:      Ptr(time.Millisecond),
				AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = client.Close()
			connsMu.Lock()
			for _, c := range serverConns {
				_ = c.Close()
			}
			connsMu.Unlock()
			wg.Wait()
		}()
		pool := client.streamingClient.Transport.(userAgentRoundTripper).base.(*spreadTransport)
		pool.h2cDial = func(_ context.Context, _, _ string) (net.Conn, error) {
			cConn, sConn := net.Pipe()
			connsMu.Lock()
			serverConns = append(serverConns, sConn)
			connsMu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer sConn.Close()
				fr := http2.NewFramer(sConn, sConn)
				outCh := make(chan func() error, 16)
				writerDone := make(chan struct{})
				go func() {
					defer close(writerDone)
					for fn := range outCh {
						if err := fn(); err != nil {
							_ = sConn.Close()
							return
						}
					}
				}()
				defer func() {
					close(outCh)
					<-writerDone
				}()
				outCh <- func() error { return fr.WriteSettings() }

				var preface [http2ClientPrefaceLen]byte
				if _, err := io.ReadFull(sConn, preface[:]); err != nil {
					return
				}
				respond412 := func(streamID uint32) {
					outCh <- func() error {
						var hdrBuf bytes.Buffer
						enc := hpack.NewEncoder(&hdrBuf)
						_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "412"})
						_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/json"})
						if err := fr.WriteHeaders(http2.HeadersFrameParam{
							StreamID:      streamID,
							BlockFragment: hdrBuf.Bytes(),
							EndHeaders:    true,
						}); err != nil {
							return err
						}
						return fr.WriteData(streamID, true, []byte(`{"seq_num_mismatch":7}`))
					}
				}
				refusedStreams := make(map[uint32]bool)
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return
					}
					switch f := f.(type) {
					case *http2.SettingsFrame:
						if !f.IsAck() {
							outCh <- func() error { return fr.WriteSettingsAck() }
						}
					case *http2.HeadersFrame:
						streamID := f.StreamID
						if attempts.Add(1) == 1 {
							refusedStreams[streamID] = true
							outCh <- func() error { return fr.WriteRSTStream(streamID, http2.ErrCodeRefusedStream) }
						} else if f.StreamEnded() {
							respond412(streamID)
						}
					case *http2.DataFrame:
						if f.StreamEnded() && !refusedStreams[f.StreamID] {
							respond412(f.StreamID)
						}
					}
				}
			}()
			return cConn, nil
		}

		_, err = client.Basin("test-basin").Stream("test-stream").Append(context.Background(), &AppendInput{
			Records: []AppendRecord{{Body: []byte("hello")}},
		})
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2 (REFUSED_STREAM must be retried under noSideEffects)", got)
		}
		var indefinite *IndefiniteAppendError
		if errors.As(err, &indefinite) {
			t.Fatalf("412 after REFUSED_STREAM must not be wrapped in IndefiniteAppendError: %v", err)
		}
		var mismatch *SeqNumMismatchError
		if !errors.As(err, &mismatch) || mismatch.AssignableSeqNum != 7 {
			t.Fatalf("got %T (%v), want SeqNumMismatchError(7)", err, err)
		}
	})
}

// stallableConn is the server's end of a pipe. Once stalled, it stops
// reading, so the client's writes block, as they do on a socket the server
// has stopped reading. waiting closes once it has stopped.
type stallableConn struct {
	net.Conn
	stalled     atomic.Bool
	waiting     chan struct{}
	waitingOnce sync.Once
	resume      chan struct{}
}

func (c *stallableConn) Read(p []byte) (int, error) {
	if c.stalled.Load() {
		c.waitingOnce.Do(func() { close(c.waiting) })
		<-c.resume
	}
	return c.Conn.Read(p)
}

// writeTrackingConn is the client's end of a pipe. It counts writes in
// progress, so a test can tell when one is blocked.
type writeTrackingConn struct {
	net.Conn
	writing atomic.Int32
}

func (c *writeTrackingConn) Write(p []byte) (int, error) {
	c.writing.Add(1)
	defer c.writing.Add(-1)
	return c.Conn.Write(p)
}

// A request whose timeout expires returns on time even while another write on
// its connection is blocked on a server that stopped reading, retires the
// stalled connection without closing the active sibling stream, and succeeds on
// a fresh connection on retry.
//
// spec: r1 C13c, T7, T7b
func TestStreamingTransportDoesNotWaitOnStalledWrite(t *testing.T) {
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	var getAttemptsMu sync.Mutex
	var getAttempts []string
	srv := &http.Server{Protocols: protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getAttemptsMu.Lock()
			getAttempts = append(getAttempts, r.Header.Get("s2-attempt"))
			getAttemptsMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tail":{"seq_num":42,"timestamp":7}}`))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
	})}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	defer func() {
		_ = srv.Close()
		<-serveDone
	}()

	client, err := New("test-token", &ClientOptions{
		Endpoints: &Endpoints{
			Account: "http://pipe",
			Basin:   "http://pipe",
		},
		RequestTimeout: 100 * time.Millisecond,
		RetryConfig: &RetryConfig{
			MaxAttempts:  2,
			MinBaseDelay: Ptr(time.Millisecond),
			MaxBaseDelay: Ptr(time.Millisecond),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	server := &stallableConn{waiting: make(chan struct{}), resume: make(chan struct{})}
	var resumeOnce sync.Once
	resumeServer := func() { resumeOnce.Do(func() { close(server.resume) }) }
	conn1Closed := make(chan struct{})
	var conn1Client *writeTrackingConn
	var dials atomic.Int32

	pool := client.streamingClient.Transport.(userAgentRoundTripper).base.(*spreadTransport)
	pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		n := dials.Add(1)
		if n > 2 {
			return nil, errors.New("unexpected third dial")
		}
		clientEnd, serverEnd := net.Pipe()
		srvConn := serverEnd
		cliConn := clientEnd
		if n == 1 {
			server.Conn = serverEnd
			srvConn = server
			conn1Client = &writeTrackingConn{Conn: &closeNotifyConn{Conn: clientEnd, closed: conn1Closed}}
			cliConn = conn1Client
		}
		select {
		case ln.conns <- srvConn:
		case <-ctx.Done():
			_ = clientEnd.Close()
			_ = serverEnd.Close()
			return nil, ctx.Err()
		}
		return cliConn, nil
	}

	var requests sync.WaitGroup
	stalledCtx, cancelStalled := context.WithCancel(context.Background())
	defer func() {
		cancelStalled()
		resumeServer()
		requests.Wait()
		_ = client.Close()
	}()

	stream := client.Basin("test-basin").Stream("test-stream")
	wantTail := StreamPosition{SeqNum: 42, Timestamp: 7}
	gotTail, err := stream.CheckTail(context.Background())
	if err != nil {
		t.Fatalf("warm-up check tail: %v", err)
	}
	if gotTail != wantTail {
		t.Fatalf("warm-up tail = %+v, want %+v", gotTail, wantTail)
	}

	// Block writes on the first connection so its write lock is held.
	server.stalled.Store(true)
	siblingErr := make(chan error, 1)
	requests.Go(func() {
		req, reqErr := http.NewRequestWithContext(stalledCtx, http.MethodPost, "http://pipe/", bytes.NewReader(make([]byte, 1<<20)))
		if reqErr != nil {
			siblingErr <- reqErr
			return
		}
		resp, rtErr := pool.RoundTrip(req)
		if rtErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		siblingErr <- rtErr
	})
	select {
	case <-server.waiting:
	case err := <-siblingErr:
		t.Fatalf("sibling stream ended before stalling: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stall on sibling write")
	}
	for deadline := time.Now().Add(2 * time.Second); conn1Client.writing.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no write blocked on the stalled server")
		}
	}

	// Attempt 1 hits the stalled connection, times out on schedule, and
	// retires it; attempt 2 dials a fresh connection and succeeds.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type tailResult struct {
		pos StreamPosition
		err error
	}
	done := make(chan tailResult, 1)
	requests.Go(func() {
		pos, err := stream.CheckTail(ctx)
		done <- tailResult{pos: pos, err: err}
	})
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("check tail while sibling write stalled: %v", res.err)
		}
		if res.pos != wantTail {
			t.Fatalf("tail = %+v, want %+v", res.pos, wantTail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("check tail did not return on time while sibling write stalled")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2 after retiring timed-out connection", got)
	}
	getAttemptsMu.Lock()
	attempts := append([]string(nil), getAttempts...)
	getAttemptsMu.Unlock()
	if len(attempts) != 2 || attempts[0] != "1" || attempts[1] != "2" {
		t.Fatalf("observed GET s2-attempt headers = %v, want [1 2]", attempts)
	}
	select {
	case <-conn1Closed:
		t.Fatal("retiring timed-out connection closed active sibling stream")
	default:
	}

	// Unblocking the server lets the sibling stream finish, after which the
	// retired connection closes immediately.
	resumeServer()
	requests.Wait()
	if err := <-siblingErr; err != nil {
		t.Fatalf("sibling stream failed after connection retired: %v", err)
	}
	select {
	case <-conn1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("retired connection did not close after its last stream ended")
	}
}

// gatedListener holds back Accept until gate closes. The kernel still completes
// the TCP handshake and buffers what the client writes, as it does for a
// server process that is frozen, so the client connects but gets no HTTP/2
// settings until the gate opens.
type gatedListener struct {
	net.Listener
	gate <-chan struct{}
}

func (l *gatedListener) Accept() (net.Conn, error) {
	<-l.gate
	return l.Listener.Accept()
}

// Once the socket is connected, the request timeout, not the connection
// timeout, bounds the wait for the server's HTTP/2 settings. A server slow to
// send them is waited for, and one that never does fails the request with a
// definite ConnectError when the request timeout expires.
//
// spec: r1 C13a, T7a, T7b
func TestStreamingTransportWaitsForServerSettingsWithinRequestTimeout(t *testing.T) {
	const connectionTimeout, requestTimeout = 200 * time.Millisecond, 1500 * time.Millisecond
	for _, tc := range []struct {
		name string
		// settingsAfter is when the server starts serving; 0 means never.
		settingsAfter time.Duration
	}{
		{"slow settings", 3 * connectionTimeout},
		{"no settings", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			gate := make(chan struct{})
			var openGate sync.Once
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv := &http.Server{Protocols: protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"tail":{"seq_num":42,"timestamp":7}}`))
			})}
			serveDone := make(chan struct{})
			go func() {
				defer close(serveDone)
				_ = srv.Serve(&gatedListener{Listener: inner, gate: gate})
			}()
			defer func() {
				openGate.Do(func() { close(gate) })
				_ = srv.Close()
				<-serveDone
			}()
			if tc.settingsAfter > 0 {
				timer := time.AfterFunc(tc.settingsAfter, func() { openGate.Do(func() { close(gate) }) })
				defer timer.Stop()
			}

			endpoint := "http://" + inner.Addr().String()
			client, err := New("test-token", &ClientOptions{
				Endpoints:         &Endpoints{Account: endpoint, Basin: endpoint},
				ConnectionTimeout: connectionTimeout,
				RequestTimeout:    requestTimeout,
				RetryConfig:       &RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			start := time.Now()
			pos, err := client.Basin("test-basin").Stream("test-stream").CheckTail(context.Background())
			elapsed := time.Since(start)
			if tc.settingsAfter > 0 {
				if err != nil {
					t.Fatalf("check tail after %v: %v", elapsed, err)
				}
				if want := (StreamPosition{SeqNum: 42, Timestamp: 7}); pos != want {
					t.Fatalf("tail = %+v, want %+v", pos, want)
				}
				return
			}
			var connectErr *ConnectError
			if !errors.As(err, &connectErr) {
				t.Fatalf("check tail failed with %T (%v), want ConnectError", err, err)
			}
			if elapsed < requestTimeout {
				t.Fatalf("check tail failed after %v, before the %v request timeout", elapsed, requestTimeout)
			}
		})
	}
}

// silentConn is a connected socket whose server never answers: writes
// succeed and reads block until it is closed.
type silentConn struct {
	once   sync.Once
	closed chan struct{}
}

func newSilentConn() *silentConn { return &silentConn{closed: make(chan struct{})} }

func (c *silentConn) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}

func (c *silentConn) Write(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
		return len(p), nil
	}
}

func (c *silentConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *silentConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (c *silentConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (c *silentConn) SetDeadline(time.Time) error      { return nil }
func (c *silentConn) SetReadDeadline(time.Time) error  { return nil }
func (c *silentConn) SetWriteDeadline(time.Time) error { return nil }

// A request that times out waiting for a socket's HTTP/2 settings marks that
// socket stale: its retry dials afresh instead of rejoining it, while a
// request already waiting on it keeps waiting. The socket closes once no
// request waits on it.
//
// spec: r1 T7, T7a, T7b
func TestStreamingTransportRetryDoesNotRejoinASilentSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const connectionTimeout, requestTimeout = 3 * time.Second, 5 * time.Second
		pool := newStreamingTransport(connectionTimeout, nil, proxyConfig{}, nil).(*spreadTransport)
		var mu sync.Mutex
		var sockets []*silentConn
		pool.h2cDial = func(context.Context, string, string) (net.Conn, error) {
			c := newSilentConn()
			mu.Lock()
			sockets = append(sockets, c)
			mu.Unlock()
			return c, nil
		}
		roundTrip := func() error {
			ctx, done := withRequestTimeout(context.Background(), requestTimeout, connectionTimeout)
			defer done()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://pipe/", nil)
			if err != nil {
				return err
			}
			resp, err := pool.RoundTrip(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			return err
		}
		dials := func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(sockets)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Go(func() { errs <- roundTrip() })
		time.Sleep(2 * time.Second)
		wg.Go(func() { errs <- roundTrip() })
		time.Sleep(3 * time.Second)
		synctest.Wait()
		var connectErr *ConnectError
		if err := <-errs; !errors.As(err, &connectErr) {
			t.Fatalf("first request failed with %T (%v), want ConnectError", err, err)
		}
		if n := dials(); n != 1 {
			t.Fatalf("dials = %d before the retry, want 1", n)
		}

		wg.Go(func() { errs <- roundTrip() })
		synctest.Wait()
		if n := dials(); n != 2 {
			t.Fatalf("dials = %d after the retry, want 2: the retry rejoined the silent socket", n)
		}
		wg.Wait()
		for range 2 {
			if err := <-errs; !errors.As(err, &connectErr) {
				t.Fatalf("request failed with %T (%v), want ConnectError", err, err)
			}
		}
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		for i, c := range sockets {
			select {
			case <-c.closed:
			default:
				t.Fatalf("socket %d left open after every request waiting on it gave up", i)
			}
		}
	})
}

// A request whose request timeout already runs, because an earlier dial it
// waited on connected, and which then times out waiting on a dial that never
// connects, has sent nothing: it fails with a definite ConnectError.
//
// spec: r1 E3, T7b
func TestStreamingTransportTimeoutWaitingOnALaterDialIsDefinite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const origin = "http://pipe"
		pool := &spreadTransport{origins: map[string]*originPool{}}
		ctx, done := withRequestTimeout(context.Background(), 5*time.Second, 3*time.Second)
		defer done()
		timerFrom(ctx).getConn()
		timerFrom(ctx).connectionEstablished()

		dial := &pendingDial{established: make(chan struct{}), done: make(chan struct{}), cancel: func() {}, waiters: 1}
		pool.origins[origin] = &originPool{dialing: []*pendingDial{dial}}
		_, _, _, _, err := pool.awaitDial(ctx, origin, dial)
		var connectErr *ConnectError
		if !errors.As(err, &connectErr) {
			t.Fatalf("got %T (%v), want ConnectError", err, err)
		}
	})
}

// fullConn is a pooled connection that rejects its first stream with x/net's
// "client conn not usable", as a healthy connection does while resets in
// flight fill the server's stream limit, and then accepts streams again.
type fullConn struct {
	rejected atomic.Bool
	closed   atomic.Bool
}

func (c *fullConn) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.rejected.CompareAndSwap(false, true) {
		return nil, errors.New("http2: client conn not usable")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
}
func (c *fullConn) ReserveNewRequest() bool { return true }
func (c *fullConn) closedOrClosing() bool   { return c.closed.Load() }
func (c *fullConn) SetDoNotReuse()          {}
func (c *fullConn) Close() error {
	c.closed.Store(true)
	return nil
}

// A connection that refuses a stream before sending it while its other
// streams are open is only full: it stays in the pool, and the request is
// retried instead of failing. One with no other streams open cannot be full,
// so it is evicted, since x/net stops a too-idle connection's idle timer when
// it refuses a stream.
//
// spec: r1 C13, C13a, C13c
func TestStreamingTransportKeepsAConnectionThatIsOnlyFull(t *testing.T) {
	for _, tc := range []struct {
		name      string
		siblings  int64
		wantEvict bool
	}{
		{"busy", 1, false},
		{"idle", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const origin = "http://pipe"
			conn := &fullConn{}
			entry := &spreadEntry{conn: conn, used: true, sessions: tc.siblings}
			pool := &spreadTransport{origins: map[string]*originPool{origin: {conns: []*spreadEntry{entry}}}}
			var dials atomic.Int32
			pool.h2cDial = func(context.Context, string, string) (net.Conn, error) {
				dials.Add(1)
				return nil, errors.New("no server")
			}

			req, err := http.NewRequest(http.MethodGet, origin+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := pool.RoundTrip(req)
			if tc.wantEvict {
				if !entry.wasEvicted() || !conn.closed.Load() {
					t.Fatalf("idle connection that refused a stream kept (evicted=%v, closed=%v)", entry.wasEvicted(), conn.closed.Load())
				}
				if err == nil || dials.Load() != 1 {
					t.Fatalf("got err=%v after %d dials, want the retry to dial a new connection", err, dials.Load())
				}
				return
			}
			if err != nil {
				t.Fatalf("request refused by a full connection: %v", err)
			}
			_ = resp.Body.Close()
			if got := pool.entryCount(origin); got != 1 || entry.wasEvicted() || conn.closed.Load() || dials.Load() != 0 {
				t.Fatalf("full connection evicted (entries=%d, evicted=%v, closed=%v, dials=%d)", got, entry.wasEvicted(), conn.closed.Load(), dials.Load())
			}
		})
	}
}

// refusingConn is a pooled connection whose ReserveNewRequest answer the test
// sets.
type refusingConn struct {
	fullConn
	refuse atomic.Bool
}

func (c *refusingConn) ReserveNewRequest() bool { return !c.refuse.Load() }

// An idle connection is evicted once it has been idle for 90 s, and a
// reservation it refused in the meantime does not restart that clock.
//
// spec: r1 C13c
func TestStreamingTransportRefusedReservationKeepsIdleClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const origin = "http://pipe"
		conn := &refusingConn{}
		entry := &spreadEntry{conn: conn, used: true, idleSince: time.Now()}
		pool := &spreadTransport{origins: map[string]*originPool{origin: {conns: []*spreadEntry{entry}}}}

		time.Sleep(80 * time.Second)
		conn.refuse.Store(true)
		if ok, _, _ := pool.tryReserve(origin, entry); ok {
			t.Fatal("reserved a connection that refused the request")
		}
		if entry.wasEvicted() {
			t.Fatal("evicted a connection that was idle for only 80s")
		}

		time.Sleep(11 * time.Second)
		conn.refuse.Store(false)
		if ok, _, _ := pool.tryReserve(origin, entry); ok {
			t.Fatal("reused a connection idle for 91s")
		}
		if !entry.wasEvicted() || !conn.closed.Load() {
			t.Fatalf("connection idle for 91s not evicted and closed (evicted=%v, closed=%v)", entry.wasEvicted(), conn.closed.Load())
		}
	})
}
