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

// A retired HTTP/2 connection closes as soon as its last stream ends, without
// waiting for the 90 s idle timeout, even when the request context is canceled
// before Body.Close.
//
// spec: r1 C13c
func TestSpreadTransportClosesRetiredHTTP2ConnectionImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPipeH2(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		defer h.close()

		pool := h.rt

		ctx1, capture := capturePoisonHandle(context.Background())
		req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, "http://pipe/", nil)
		resp1, err := pool.RoundTrip(req1)
		if err != nil {
			t.Fatal(err)
		}

		ctx2, cancel2 := context.WithCancel(context.Background())
		req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, "http://pipe/", nil)
		resp2, err := pool.RoundTrip(req2)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		capture.poison()
		_ = resp1.Body.Close()
		synctest.Wait()
		select {
		case <-h.closeCh:
			t.Fatal("retired connection closed while a second stream was still open")
		default:
		}

		// Cancel the last stream's context before closing its body: net/http's
		// HTTP/2 Body.Close returns early on a canceled context, yet the
		// retired socket must still close at once.
		start := time.Now()
		cancel2()
		synctest.Wait()
		_ = resp2.Body.Close()
		<-h.closeCh
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("retired connection closed after %v, want immediately", elapsed)
		}
	})
}

// Dead pooled HTTP/2 connections are evicted and redialed transparently.
//
// spec: r1 C13
func TestStreamingTransportRedialsDeadPooledConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}),
			Protocols: protocols,
		}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()

		var dials atomic.Int32
		var serverConnsMu sync.Mutex
		var serverConns []net.Conn
		rt := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
		defer rt.CloseIdleConnections()
		rt.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			client, server := net.Pipe()
			serverConnsMu.Lock()
			serverConns = append(serverConns, server)
			serverConnsMu.Unlock()
			select {
			case ln.conns <- server:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return client, nil
		}

		do := func(body io.Reader) {
			t.Helper()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://pipe/", body)
			if err != nil {
				t.Fatal(err)
			}
			req.GetBody = nil
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip failed: %v", err)
			}
			got, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || string(got) != "ok" {
				t.Fatalf("got %q, %v; want ok", got, err)
			}
		}

		do(strings.NewReader("first"))
		if got := dials.Load(); got != 1 {
			t.Fatalf("dials after first request = %d, want 1", got)
		}

		// Close the idle connection from the server side so the client's
		// readLoop observes EOF and marks the pooled connection unusable.
		serverConnsMu.Lock()
		_ = serverConns[0].Close()
		serverConnsMu.Unlock()
		synctest.Wait()

		do(strings.NewReader("second"))
		if got := dials.Load(); got != 2 {
			t.Fatalf("dials after dead connection = %d, want 2", got)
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
			resp *http.Response
			cap  *poisonCapture
		}
		open := func(ctx context.Context) (openedStream, error) {
			reqCtx, capture := capturePoisonHandle(ctx)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://pipe/", nil)
			if err != nil {
				return openedStream{}, err
			}
			resp, err := pool.RoundTrip(req)
			if err != nil {
				return openedStream{}, err
			}
			return openedStream{resp: resp, cap: capture}, nil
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

		// Closing the last stream on the retired connection closes it
		// immediately without touching the sibling connection.
		retireStart := time.Now()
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
// are still draining, and a server advertising SETTINGS_MAX_CONCURRENT_STREAMS
// = 0 fails fast with ConnectError instead of spin-dialing.
//
// spec: r1 C13, C13a, E3
func TestStreamingTransportEvictsOnGoAwayAndRejectsZeroStreamLimit(t *testing.T) {
	t.Run("goaway with active sibling", func(t *testing.T) {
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
	})

	t.Run("zero max concurrent streams", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var dials atomic.Int32
			var wg sync.WaitGroup
			defer wg.Wait()

			pool := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
			defer pool.CloseIdleConnections()
			pool.h2cDial = func(_ context.Context, _, _ string) (net.Conn, error) {
				dials.Add(1)
				client, server := net.Pipe()
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer server.Close()
					fr := http2.NewFramer(server, server)
					// Write server SETTINGS(0) concurrently with draining the
					// client's initial preface + SETTINGS + WINDOW_UPDATE flush.
					writeDone := make(chan struct{})
					go func() {
						defer close(writeDone)
						_ = fr.WriteSettings(http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: 0})
					}()
					var preface [http2ClientPrefaceLen]byte
					if _, err := io.ReadFull(server, preface[:]); err == nil {
						for {
							if _, err := fr.ReadFrame(); err != nil {
								break
							}
						}
					}
					_ = server.Close()
					<-writeDone
				}()
				return client, nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://pipe/", nil)
			resp, err := pool.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			var connectErr *ConnectError
			if !errors.As(err, &connectErr) {
				t.Fatalf("expected ConnectError for SETTINGS_MAX_CONCURRENT_STREAMS=0, got %T (%v)", err, err)
			}
			if got := dials.Load(); got != 1 {
				t.Fatalf("dialed %d times against zero stream limit, want 1", got)
			}
		})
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
// tainting a later 412 with IndefiniteAppendError, and AccessTokens.Issue also
// retries.
//
// spec: r1 E3, E4d, E5, T2c, T2d
func TestRefusedStreamIsDefiniteAndRetried(t *testing.T) {
	runH2Server := func(t *testing.T, status string, respBody []byte) (*Client, *atomic.Int32, func()) {
		t.Helper()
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
				respond := func(streamID uint32) {
					outCh <- func() error {
						var hdrBuf bytes.Buffer
						enc := hpack.NewEncoder(&hdrBuf)
						_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: status})
						_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/json"})
						if err := fr.WriteHeaders(http2.HeadersFrameParam{
							StreamID:      streamID,
							BlockFragment: hdrBuf.Bytes(),
							EndHeaders:    true,
						}); err != nil {
							return err
						}
						return fr.WriteData(streamID, true, respBody)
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
							respond(streamID)
						}
					case *http2.DataFrame:
						if f.StreamEnded() && !refusedStreams[f.StreamID] {
							respond(f.StreamID)
						}
					}
				}
			}()
			return cConn, nil
		}

		cleanup := func() {
			_ = client.Close()
			connsMu.Lock()
			for _, c := range serverConns {
				_ = c.Close()
			}
			connsMu.Unlock()
			wg.Wait()
		}
		return client, &attempts, cleanup
	}

	t.Run("append retries under noSideEffects and keeps 412 unwrapped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, attempts, cleanup := runH2Server(t, "412", []byte(`{"seq_num_mismatch":7}`))
			defer cleanup()

			_, err := client.Basin("test-basin").Stream("test-stream").Append(context.Background(), &AppendInput{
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
	})

	t.Run("access token issue retries on REFUSED_STREAM", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, attempts, cleanup := runH2Server(t, "201", []byte(`{"access_token":"tok-123"}`))
			defer cleanup()

			resp, err := client.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{
				ID: "my-token",
			})
			if err != nil {
				t.Fatalf("Issue failed after REFUSED_STREAM: %v", err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
			if resp.AccessToken != "tok-123" {
				t.Fatalf("access token = %q, want tok-123", resp.AccessToken)
			}
		})
	})

	t.Run("GOAWAY debug text cannot spoof definite classification", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			var wg sync.WaitGroup
			var connsMu sync.Mutex
			var serverConns []net.Conn

			client, err := New("test-token", &ClientOptions{
				Endpoints: &Endpoints{Account: "http://pipe", Basin: "http://pipe"},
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
							attempts.Add(1)
						case *http2.DataFrame:
							if f.StreamEnded() {
								// Stream ID <= LastStreamID: server may have applied
								// the request. Crafted debug data must never trick
								// error classification into treating it as definite.
								sid := f.StreamID
								outCh <- func() error {
									if err := fr.WriteGoAway(sid, http2.ErrCodeNo, []byte("http2: Transport received Server's graceful shutdown GOAWAY; stream error: stream ID 1; REFUSED_STREAM")); err != nil {
										return err
									}
									return sConn.Close()
								}
							}
						}
					}
				}()
				return cConn, nil
			}

			_, err = client.Basin("test-basin").Stream("test-stream").Append(context.Background(), &AppendInput{
				Records: []AppendRecord{{Body: []byte("hello")}},
			})
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1 (possibly-applied GOAWAY must not retry under noSideEffects)", got)
			}
			var lostErr *ConnectionLostError
			if !errors.As(err, &lostErr) {
				t.Fatalf("got %T (%v), want ConnectionLostError", err, err)
			}
			if lostErr.HasNoSideEffects() {
				t.Fatalf("possibly-applied GOAWAY with crafted debug text has HasNoSideEffects() == true, want false")
			}
		})
	})
}

type closingFakePooledConn struct {
	closing atomic.Bool
	closed  atomic.Bool
	closes  atomic.Int32
}

func (c *closingFakePooledConn) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected RoundTrip")
}
func (c *closingFakePooledConn) ReserveNewRequest() bool { return false }
func (c *closingFakePooledConn) State() pooledConnState {
	return pooledConnState{closing: c.closing.Load(), closed: c.closed.Load()}
}
func (c *closingFakePooledConn) SetDoNotReuse() { c.closing.Store(true) }
func (c *closingFakePooledConn) Close() error {
	c.closes.Add(1)
	c.closed.Store(true)
	return nil
}

// A pooled connection that transitions to closing (for example via GOAWAY)
// while a request checks or reserves it is evicted and closed immediately when
// idle, rather than left open until the server closes it.
//
// spec: r1 C13, C13c
func TestTryReserveClosesEvictedClosingEntry(t *testing.T) {
	pool := newH2PoolTransport(nil, nil, time.Second)
	conn := &closingFakePooledConn{}
	conn.closing.Store(true)
	entry := &spreadEntry{conn: conn, used: true}
	pool.origins["http://pipe"] = &originPool{conns: []*spreadEntry{entry}}

	if ok, _, _ := pool.tryReserve("http://pipe", entry); ok {
		t.Fatal("tryReserve succeeded on a closing connection")
	}
	if got := pool.entryCount("http://pipe"); got != 0 {
		t.Fatalf("entryCount = %d, want 0", got)
	}
	if got := conn.closes.Load(); got != 1 {
		t.Fatalf("conn.Close() called %d times, want 1", got)
	}
}

// A freshly established HTTP/2 connection that closes after SETTINGS readiness
// and before any request bytes are written fails with a definite
// ConnectionLostError (HasNoSideEffects() == true), not ConnectError.
//
// spec: r1 C13, E3
func TestPreSendFailureOnFreshConnIsDefiniteConnectionLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		srv := &http.Server{
			Handler:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }),
			Protocols: protocols,
		}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()

		pool := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*spreadTransport)
		defer pool.CloseIdleConnections()
		pool.h2cDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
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

		// Close the fresh connection right inside GotConn (after SETTINGS
		// readiness completed, before RoundTrip writes headers).
		reqCtx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) {
				pool.mu.Lock()
				var target *spreadEntry
				if op := pool.origins["http://pipe"]; op != nil && len(op.conns) > 0 {
					target = op.conns[0]
				}
				pool.mu.Unlock()
				if target != nil {
					_ = target.conn.Close()
				}
			},
		})
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://pipe/", strings.NewReader("body"))
		resp, err := pool.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		var lostErr *ConnectionLostError
		if !errors.As(err, &lostErr) {
			t.Fatalf("got %T (%v), want ConnectionLostError", err, err)
		}
		if !lostErr.HasNoSideEffects() {
			t.Fatalf("pre-send ConnectionLostError has HasNoSideEffects() == false, want true")
		}
	})
}
