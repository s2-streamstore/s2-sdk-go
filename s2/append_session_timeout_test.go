package s2

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// slowHandshakeListener delays each connection's first read, so its TLS
// handshake takes that long.
type slowHandshakeListener struct {
	net.Listener
	delay time.Duration
}

func (l *slowHandshakeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowFirstReadConn{Conn: conn, delay: l.delay}, nil
}

type slowFirstReadConn struct {
	net.Conn
	delay   time.Duration
	started atomic.Bool
}

func (c *slowFirstReadConn) Read(p []byte) (int, error) {
	if !c.started.Swap(true) {
		time.Sleep(c.delay)
	}
	return c.Conn.Read(p)
}

// newSlowHandshakeStream returns a stream whose server takes handshake to
// finish each TLS handshake and then acks every batch at once.
func newSlowHandshakeStream(t *testing.T, handshake, connectionTimeout, requestTimeout time.Duration) *StreamClient {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		_ = flusher.Flush()
		frames := framing.NewFrameReader(r.Body)
		for seqNum := uint64(0); ; seqNum++ {
			if _, err := frames.ReadFrame(); err != nil {
				return
			}
			ack, err := framing.MarshalProtoFrame(&pb.AppendAck{
				Start: &pb.StreamPosition{SeqNum: seqNum},
				End:   &pb.StreamPosition{SeqNum: seqNum + 1},
				Tail:  &pb.StreamPosition{SeqNum: seqNum + 1},
			}, framing.CompressionNone)
			if err != nil {
				return
			}
			_, _ = w.Write(ack)
			_ = flusher.Flush()
		}
	}))
	server.EnableHTTP2 = true
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Listener = &slowHandshakeListener{Listener: server.Listener, delay: handshake}
	server.StartTLS()
	client := newTestClient(t, &ClientOptions{
		Endpoints:         &Endpoints{Account: server.URL, Basin: server.URL},
		HTTPClient:        server.Client(),
		ConnectionTimeout: new(connectionTimeout),
		RequestTimeout:    new(requestTimeout),
		RetryConfig:       &RetryConfig{MaxAttempts: new(1)},
	})
	t.Cleanup(func() {
		_ = client.Close()
		server.Close()
	})
	return client.Basin("my-basin").Stream("s")
}

func appendOneBatch(t *testing.T, stream *StreamClient) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Canceled before Close, so a failed check never leaves Close waiting.
	defer session.Close()
	defer cancel()
	ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ticket.Ack(ctx)
	return err
}

// Time spent establishing the connection does not count against the request
// timeout: a handshake longer than it still leaves the response its full time.
//
// spec: r1 T7a, T7b
func TestAppendSessionRequestTimeoutExcludesConnecting(t *testing.T) {
	stream := newSlowHandshakeStream(t, 500*time.Millisecond, 5*time.Second, 300*time.Millisecond)
	if err := appendOneBatch(t, stream); err != nil {
		t.Fatalf("append after a slow handshake: %v", err)
	}
}

// A connection that takes longer than the connection timeout fails with
// ConnectError, even when the request timeout is shorter.
//
// spec: r1 T7a
func TestAppendSessionSlowConnectFailsWithConnectError(t *testing.T) {
	stream := newSlowHandshakeStream(t, 600*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond)
	err := appendOneBatch(t, stream)
	var connectErr *ConnectError
	if !errors.As(err, &connectErr) {
		t.Fatalf("got %T (%v), want ConnectError", err, err)
	}
}

// A non-2xx response whose body stalls past the request timeout fails with
// that response's status, and is not retried as a timeout.
//
// spec: r1 T7
func TestAppendSessionStalledErrorBodyKeepsItsStatus(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"stream_not_found",`))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	defer server.Close()
	defer close(release)
	client := newTestClient(t, &ClientOptions{
		Endpoints:      &Endpoints{Account: server.URL, Basin: server.URL},
		RequestTimeout: new(300 * time.Millisecond),
		RetryConfig:    &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)},
	})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	session, err := client.Basin("my-basin").Stream("s").AppendSession(ctx, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer session.Close()
	defer cancel()
	ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	_, ackErr := ticket.Ack(ctx)
	closeErr := session.Close()
	// The session's terminal failure is always the 404 ServerError (spec A8b,
	// T7); the ticket gets either that ServerError (if bytes left the SDK
	// before 404 arrived) or SessionClosedError wrapping it (spec A6a).
	var serverErr *ServerError
	if !errors.As(closeErr, &serverErr) || serverErr.Status != http.StatusNotFound {
		t.Fatalf("Close(): got %T (%v), want a ServerError with status 404", closeErr, closeErr)
	}
	var ackS2 S2Error
	if !errors.As(ackErr, &ackS2) || !errors.As(ackS2.RootCause(), &serverErr) || serverErr.Status != http.StatusNotFound {
		t.Fatalf("Ack(): got %T (%v), want root cause ServerError with status 404", ackErr, ackErr)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("sent %d requests, want 1", got)
	}
}
