package s2

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// newSlowHandshakeClients returns clients of a server that takes handshake to
// finish each TLS handshake and then answers at once. The "SDK pool" client
// sends unary calls as New does without an HTTPClient; the "caller
// HTTPClient" client sends them through the test server's client. Both trust
// the test certificate.
func newSlowHandshakeClients(t *testing.T, handshake, connectionTimeout, requestTimeout time.Duration) map[string]*Client {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/streams/s/records/tail":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tail":{"seq_num":0,"timestamp":0}}`))
		case "/v1/metrics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"values":[]}`))
		default:
			if r.Header.Get("Content-Type") == "s2s/proto" {
				// A read session: one heartbeat, then a clean end.
				frame, _ := framing.MarshalProtoFrame(&pb.ReadBatch{Tail: &pb.StreamPosition{}}, framing.CompressionNone)
				_, _ = w.Write(frame)
				return
			}
			w.Header().Set("Content-Type", "application/protobuf")
		}
	}))
	server.EnableHTTP2 = true
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Listener = &slowHandshakeListener{Listener: server.Listener, delay: handshake}
	server.StartTLS()
	t.Cleanup(server.Close)
	opts := func(httpClient *http.Client) *ClientOptions {
		return &ClientOptions{
			Endpoints:         &Endpoints{Account: server.URL, Basin: server.URL},
			HTTPClient:        httpClient,
			ConnectionTimeout: connectionTimeout,
			RequestTimeout:    requestTimeout,
			RetryConfig:       &RetryConfig{MaxAttempts: 1},
		}
	}
	callerClient := newTestClient(t, opts(server.Client()))
	// New's own unary client, on a pool that trusts the test certificate.
	poolClient := newTestClient(t, opts(server.Client()))
	unary := *newTestClient(t, opts(nil)).httpClient
	unary.Transport = poolClient.streamingClient.Transport
	poolClient.httpClient = &unary
	for _, client := range []*Client{callerClient, poolClient} {
		t.Cleanup(func() { _ = client.Close() })
	}
	return map[string]*Client{"SDK pool": poolClient, "caller HTTPClient": callerClient}
}

var slowHandshakeClientNames = []string{"SDK pool", "caller HTTPClient"}

var unaryCalls = map[string]func(context.Context, *Client) error{
	"check tail": func(ctx context.Context, c *Client) error {
		_, err := c.Basin("my-basin").Stream("s").CheckTail(ctx)
		return err
	},
	"read": func(ctx context.Context, c *Client) error {
		_, err := c.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Count: Ptr(uint64(1))})
		return err
	},
	"metrics": func(ctx context.Context, c *Client) error {
		_, err := c.Metrics.Account(ctx, &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
		return err
	},
}

// spec: r1 T7a, T7b
func TestUnaryRequestTimeoutExcludesConnecting(t *testing.T) {
	for _, clientName := range slowHandshakeClientNames {
		for callName, call := range unaryCalls {
			t.Run(clientName+"/"+callName, func(t *testing.T) {
				// A new server for each call, so each one waits for a handshake.
				client := newSlowHandshakeClients(t, 500*time.Millisecond, 5*time.Second, 300*time.Millisecond)[clientName]
				if err := call(context.Background(), client); err != nil {
					t.Fatalf("call after a slow handshake: %v", err)
				}
			})
		}
	}
}

// spec: r1 T7a
func TestUnarySlowConnectFailsWithConnectError(t *testing.T) {
	for _, clientName := range slowHandshakeClientNames {
		for callName, call := range unaryCalls {
			t.Run(clientName+"/"+callName, func(t *testing.T) {
				// A new server for each call, so a dial an earlier call gave up
				// on cannot serve it.
				client := newSlowHandshakeClients(t, 600*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond)[clientName]
				err := call(context.Background(), client)
				var connectErr *ConnectError
				if !errors.As(err, &connectErr) {
					t.Fatalf("got %T (%v), want ConnectError", err, err)
				}
			})
		}
	}
}

func readSessionToEnd(t *testing.T, client *Client) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, &ReadOptions{Start: ReadFromSeqNum(0), Wait: Ptr(uint32(0))})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for session.Next() {
	}
	return session.Err()
}

// spec: r1 T7a, T7b
func TestReadSessionRequestTimeoutExcludesConnecting(t *testing.T) {
	client := newSlowHandshakeClients(t, 500*time.Millisecond, 5*time.Second, 300*time.Millisecond)["SDK pool"]
	if err := readSessionToEnd(t, client); err != nil {
		t.Fatalf("read session after a slow handshake: %v", err)
	}
}

// spec: r1 T7a
func TestReadSessionSlowConnectFailsWithConnectError(t *testing.T) {
	client := newSlowHandshakeClients(t, 600*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond)["SDK pool"]
	err := readSessionToEnd(t, client)
	var connectErr *ConnectError
	if !errors.As(err, &connectErr) {
		t.Fatalf("got %T (%v), want ConnectError", err, err)
	}
}

// spec: r1 T7b
func TestUnaryReadWithWaitExtendsRequestTimeout(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(400 * time.Millisecond):
		}
		return okResponse(req, http.NoBody), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:      testEndpoints,
		HTTPClient:     &http.Client{Transport: rt},
		RequestTimeout: 100 * time.Millisecond,
		RetryConfig:    &RetryConfig{MaxAttempts: 1},
	})
	_, err := client.Basin("my-basin").Stream("s").Read(context.Background(), &ReadOptions{Count: Ptr(uint64(1)), Wait: Ptr(uint32(1))})
	if err != nil {
		t.Fatalf("read with wait: %v", err)
	}
}

// spec: r1 C8, T7
func TestRedirectWithStalledBodyKeepsItsStatus(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://elsewhere.test/")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte("moved"))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	calls := map[string]func(context.Context, *Client) error{
		"append session": func(ctx context.Context, c *Client) error {
			session, err := c.Basin("my-basin").Stream("s").AppendSession(ctx, nil)
			if err != nil {
				return err
			}
			defer session.Close()
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
			if err != nil {
				return err
			}
			_, ackErr := ticket.Ack(ctx)
			if ackErr == nil {
				return nil
			}
			// Return the session's terminal failure (spec A8b): if 307 arrived
			// before req.Body.Read copied the batch, ticket.Ack returns
			// SessionClosedError wrapping it (spec A6a).
			if closeErr := session.Close(); closeErr != nil {
				return closeErr
			}
			return ackErr
		},
	}
	for name, call := range unaryCalls {
		calls[name] = call
	}
	for _, clientName := range []string{"SDK pool", "caller HTTPClient"} {
		for callName, call := range calls {
			t.Run(clientName+"/"+callName, func(t *testing.T) {
				opts := &ClientOptions{
					Endpoints:      &Endpoints{Account: server.URL, Basin: server.URL},
					RequestTimeout: 200 * time.Millisecond,
					RetryConfig:    &RetryConfig{MaxAttempts: 1},
				}
				if clientName == "caller HTTPClient" {
					opts.HTTPClient = &http.Client{}
				}
				client := newTestClient(t, opts)
				t.Cleanup(func() { _ = client.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				err := call(ctx, client)
				var serverErr *ServerError
				if !errors.As(err, &serverErr) || serverErr.Status != http.StatusTemporaryRedirect {
					t.Fatalf("got %v, want a ServerError with status 307", err)
				}
			})
		}
	}
}

// spec: r1 T7a, T7b
func TestRequestTimerReportsTheTimeoutThatExpired(t *testing.T) {
	for _, tc := range []struct {
		name              string
		connectionTimeout time.Duration
		gotConn           bool
		want              error
	}{
		{name: "no connection", connectionTimeout: 20 * time.Millisecond, want: errNoConnection},
		{name: "connected", connectionTimeout: time.Hour, gotConn: true, want: errRequestTimedOut},
		{name: "connected with no connection timeout", gotConn: true, want: errRequestTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			ctx, stop := timeRequest(ctx, cancel, 20*time.Millisecond, tc.connectionTimeout)
			defer func() { _ = stop() }()
			trace := httptrace.ContextClientTrace(ctx)
			trace.GetConn("host:443")
			if tc.gotConn {
				trace.GotConn(httptrace.GotConnInfo{})
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("no timeout expired")
			}
			if cause := context.Cause(ctx); !errors.Is(cause, tc.want) {
				t.Fatalf("got %v, want %v", cause, tc.want)
			}
		})
	}
}

// A request that had a connection may have been sent, so a later failure to
// connect, such as when net/http resends it, doesn't make it definite.
//
// spec: r1 E3
func TestFailedConnectingOnlyBeforeTheFirstConnection(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, time.Hour, time.Hour)
	defer func() { _ = stop() }()
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	if !failedConnecting(ctx) {
		t.Fatal("waiting for the first connection: want failedConnecting")
	}
	trace.GotConn(httptrace.GotConnInfo{})
	trace.GetConn("host:443")
	if failedConnecting(ctx) {
		t.Fatal("waiting for a second connection: want not failedConnecting")
	}
}

// A connection timeout that fires just as the request gets a connection may
// let the request go out, so the error is not a definite ConnectError.
//
// spec: r1 E3, T7a
func TestConnectionTimeoutRacingAConnectionIsNotDefinite(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, time.Hour, 10*time.Millisecond)
	defer func() { _ = stop() }()
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	<-ctx.Done()
	trace.GotConn(httptrace.GotConnInfo{})

	err := requestTimeoutError(ctx, nil, "request", time.Hour, 10*time.Millisecond)
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) || timeoutErr.HasNoSideEffects() {
		t.Fatalf("got %v, want a TimeoutError that may have taken effect", err)
	}
}

// A timer that fired keeps the cause it fired with, so stop reports it even
// when the request gets a connection afterward, and the timer isn't re-armed.
//
// spec: r1 T7a, T7b
func TestRequestTimerStopReportsTheTimeoutThatFired(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, time.Hour, 10*time.Millisecond)
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	<-ctx.Done()
	trace.GotConn(httptrace.GotConnInfo{})
	for i := range 2 {
		if fired := stop(); !errors.Is(fired, errNoConnection) {
			t.Fatalf("stop %d: got %v, want errNoConnection", i+1, fired)
		}
	}
}

// The request timeout runs from the request's first connection: a second
// GetConn, such as when net/http resends a request, doesn't restart the
// connection timeout.
//
// spec: r1 T7a, T7b
func TestRequestTimerIgnoresConnectionsAfterTheFirst(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, time.Hour, 10*time.Millisecond)
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	trace.GotConn(httptrace.GotConnInfo{})
	trace.GetConn("host:443")
	select {
	case <-ctx.Done():
		t.Fatalf("a timeout expired: %v", context.Cause(ctx))
	case <-time.After(50 * time.Millisecond):
	}
	if fired := stop(); fired != nil {
		t.Fatalf("stop: got %v, want nil", fired)
	}
}

// A stopped timer stays stopped, even if the request gets a connection while
// no connection timeout runs.
//
// spec: r1 T7b
func TestRequestTimerStaysStopped(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, 10*time.Millisecond, 0)
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	if fired := stop(); fired != nil {
		t.Fatalf("stop: got %v, want nil", fired)
	}
	trace.GotConn(httptrace.GotConnInfo{})
	select {
	case <-ctx.Done():
		t.Fatalf("the stopped timer fired: %v", context.Cause(ctx))
	case <-time.After(50 * time.Millisecond):
	}
}

// A timeout that fired as the response began is reported as itself, even
// before the timer's callback canceled the request.
//
// spec: r1 T7b
func TestAppendSessionReportsATimeoutThatFiredAsTheResponseBegan(t *testing.T) {
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 1})
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: req}, nil
	})
	stream.basinClient.client = &Client{streamingClient: &http.Client{Transport: rt}}
	session := newTransportSession(stream, nil)
	session.resolved = make(chan struct{})
	// The timer fired, but its callback hasn't canceled the request yet.
	session.stopTimer = func() error { return errRequestTimedOut }
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.test/v1/streams/s/records", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, pipeWriter := io.Pipe()

	session.connectAndRead(req, pipeWriter, time.Second, time.Second)
	select {
	case err := <-session.errorsCh:
		var timeoutErr *TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("got %v, want a TimeoutError", err)
		}
	default:
		t.Fatal("reported no error")
	}
}

// stop returns the same result each time it is called.
//
// spec: r1 T7b
func TestRequestTimerStopIsIdempotent(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	_, stop := timeRequest(ctx, cancel, time.Hour, time.Hour)
	for i := range 2 {
		if fired := stop(); fired != nil {
			t.Fatalf("stop %d: got %v, want nil", i+1, fired)
		}
	}
}

// A second GotConn, such as when net/http resends a request on a new
// connection, doesn't restart the request timeout.
//
// spec: r1 T7b
func TestRequestTimerRunsFromTheFirstConnection(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	ctx, stop := timeRequest(ctx, cancel, 200*time.Millisecond, time.Hour)
	defer func() { _ = stop() }()
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("host:443")
	trace.GotConn(httptrace.GotConnInfo{})
	start := time.Now()
	time.Sleep(150 * time.Millisecond)
	trace.GotConn(httptrace.GotConnInfo{})
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the request timeout never expired")
	}
	// Restarted at the second GotConn, it would expire at 350ms.
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Fatalf("the request timeout expired after %v, want about 200ms from the first connection", elapsed)
	}
}

// When a caller-supplied HTTPClient.Timeout expires while establishing a TLS
// connection, the call fails with a definite ConnectError, not TimeoutError.
//
// spec: r1 T7a, E3
func TestHTTPClientTimeoutDuringTLSHandshakeIsConnectError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connsMu sync.Mutex
	var held []net.Conn
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			held = append(held, c)
			connsMu.Unlock()
		}
	}()
	defer func() {
		_ = ln.Close()
		<-acceptDone
		connsMu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		connsMu.Unlock()
	}()

	endpoint := "https://" + ln.Addr().String()
	client := newTestClient(t, &ClientOptions{
		Endpoints:         &Endpoints{Account: endpoint, Basin: endpoint},
		ConnectionTimeout: time.Hour,
		RequestTimeout:    time.Hour,
		HTTPClient:        &http.Client{Timeout: 50 * time.Millisecond},
		RetryConfig:       &RetryConfig{MaxAttempts: 1},
	})
	_, err = client.Basin("valid-basin").Stream("s").Append(context.Background(), &AppendInput{
		Records: []AppendRecord{{Body: []byte("x")}},
	})
	var connectErr *ConnectError
	if !errors.As(err, &connectErr) {
		t.Fatalf("got %T (%v), want ConnectError", err, err)
	}
	if !connectErr.HasNoSideEffects() {
		t.Fatal("ConnectError during TLS handshake should have HasNoSideEffects() == true")
	}
}
