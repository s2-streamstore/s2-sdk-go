package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// spec: r1 C12, E3
func TestClosedClientFailsCallsWithClientClosedError(t *testing.T) {
	var sent atomic.Int32
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent.Add(1)
		return jsonResponse(http.StatusOK, "", `[]`), nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, HTTPClient: &http.Client{Transport: rt}})
	client.streamingClient = &http.Client{Transport: rt}
	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	ctx := context.Background()
	stream := client.Basin("my-basin").Stream("s")
	calls := map[string]func() error{
		"list locations": func() error { _, err := client.Locations.List(ctx); return err },
		"append": func() error {
			_, err := stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			return err
		},
		"append session": func() error { _, err := stream.AppendSession(ctx, nil); return err },
		"read session":   func() error { _, err := stream.ReadSession(ctx, nil); return err },
	}
	for name, call := range calls {
		err := call()
		var closed *ClientClosedError
		if !errors.As(err, &closed) || !closed.HasNoSideEffects() || closed.IsRetryable() {
			t.Errorf("%s: expected a definite, non-retryable ClientClosedError, got %v", name, err)
		}
	}
	if n := sent.Load(); n != 0 {
		t.Fatalf("expected no requests after close, got %d", n)
	}
}

// Calls and sessions running when the client closes fail with an
// AbortedError that carries no context error.
//
// spec: r1 C12, R9d
func TestClientCloseAbortsWhatIsRunning(t *testing.T) {
	started := make(chan struct{}, 4)
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		started <- struct{}{}
		if req.URL.Path == "/v1/basins" {
			// The call then waits an hour to retry.
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Hour), MaxBaseDelay: Ptr(time.Hour)},
	})
	client.streamingClient = &http.Client{Transport: rt}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(map[string]error)
	var mu sync.Mutex
	run := func(name string, call func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := call()
			mu.Lock()
			errs[name] = err
			mu.Unlock()
		}()
	}
	run("unary call", func() error { _, err := client.Locations.List(ctx); return err })
	run("unary call waiting to retry", func() error { _, err := client.Basins.List(ctx, nil); return err })
	session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	run("read session", func() error {
		for session.Next() {
		}
		return session.Err()
	})
	appendSession, err := client.Basin("my-basin").Stream("s").AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("open append session: %v", err)
	}
	defer appendSession.Close()
	run("append session", func() error {
		future, err := appendSession.Submit(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			return err
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			return err
		}
		_, err = ticket.Ack(ctx)
		return err
	})
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("requests never started")
		}
	}

	_ = client.Close()
	wg.Wait()
	for name, err := range errs {
		var aborted *AbortedError
		if !errors.As(err, &aborted) || errors.Unwrap(aborted) != nil || aborted.IsRetryable() {
			t.Errorf("%s: expected an AbortedError without a cause, got %v", name, err)
		}
	}
}

// spec: r1 C12
func TestClientCloseClosesConnectionsAndCancelsConnects(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/v1/streams/s/records" {
			// Ends the read session, leaving its connection pooled.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid","message":"stop"}`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()

	client := newTestClient(t, &ClientOptions{Endpoints: &Endpoints{Account: srv.URL, Basin: srv.URL}})
	if _, err := client.Locations.List(context.Background()); err != nil {
		t.Fatalf("list locations: %v", err)
	}
	read, err := client.Basin("my-basin").Stream("s").ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	for read.Next() {
	}
	_ = read.Close()
	if got := open.Load(); got != 2 {
		t.Fatalf("expected a unary and a streaming connection before close, got %d", got)
	}

	// A server that accepts but never answers leaves the TLS handshake of a
	// streaming connect hanging.
	stalled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	var accepted []net.Conn
	var acceptedMu sync.Mutex
	dialed := make(chan struct{})
	t.Cleanup(func() {
		acceptedMu.Lock()
		defer acceptedMu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := stalled.Accept()
			if err != nil {
				return
			}
			acceptedMu.Lock()
			accepted = append(accepted, conn)
			if len(accepted) == 1 {
				close(dialed)
			}
			acceptedMu.Unlock()
		}
	}()
	stalledClient := newTestClient(t, &ClientOptions{
		Endpoints:         &Endpoints{Account: stalled.Addr().String(), Basin: stalled.Addr().String()},
		ConnectionTimeout: time.Minute,
	})
	session, err := stalledClient.Basin("my-basin").Stream("s").ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	ended := make(chan struct{})
	go func() {
		for session.Next() {
		}
		close(ended)
	}()
	select {
	case <-dialed:
	case <-time.After(5 * time.Second):
		t.Fatal("the streaming connect never started")
	}

	start := time.Now()
	_ = client.Close()
	_ = stalledClient.Close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("close took %v", elapsed)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled connect wasn't canceled")
	}
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still open after close", open.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A replaced http.DefaultTransport's TLS dialer is tracked too, and still
// negotiates HTTP/2.
//
// spec: r1 C12
func TestClientCloseClosesConnectionsFromACustomTLSDialer(t *testing.T) {
	var open atomic.Int32
	var proto atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proto.Store(int32(req.ProtoMajor))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	tlsConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.NextProtos = []string{"h2", "http/1.1"}
	previous := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, network, addr)
		},
	}
	defer func() { http.DefaultTransport = previous }()

	client := newTestClient(t, &ClientOptions{Endpoints: &Endpoints{Account: srv.URL, Basin: srv.URL}})
	if _, err := client.Locations.List(context.Background()); err != nil {
		t.Fatalf("list locations: %v", err)
	}
	if got := proto.Load(); got != 2 {
		t.Fatalf("request used HTTP/%d, want HTTP/2", got)
	}
	if open.Load() != 1 {
		t.Fatalf("expected one open connection before close, got %d", open.Load())
	}
	_ = client.Close()
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still open after close", open.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
