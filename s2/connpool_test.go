package s2

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
	rt      *http.Transport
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

	h.rt = newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*schemeAwareTransport).h2c
	h.rt.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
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

		pool := newSpreadTransport(func() http.RoundTripper { return h.rt })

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
		rt := newStreamingTransport(time.Second, nil, proxyConfig{}, nil).(*schemeAwareTransport).h2c
		defer rt.CloseIdleConnections()
		rt.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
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
