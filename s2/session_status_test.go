package s2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// spec: r1 T9
func TestSessionsFailOnNon200SuccessStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Body != nil {
			// Read one byte so the submitted batch is sent before the 204
			// fails the session; otherwise A6a settles an unsent batch behind
			// an indefinite ProtocolError with SessionClosedError.
			var buf [1]byte
			_, _ = r.Body.Read(buf[:])
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	client := newTestClient(t, &ClientOptions{
		Endpoints:   &Endpoints{Account: srv.URL, Basin: srv.URL},
		RetryConfig: &RetryConfig{MaxAttempts: new(1)},
	})
	stream := client.Basin("my-basin").Stream("s")

	t.Run("append", func(t *testing.T) {
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ticket.Ack(ctx); !errors.As(err, new(*ProtocolError)) {
			t.Fatalf("expected ProtocolError, got %v", err)
		}
	})
	t.Run("read", func(t *testing.T) {
		session, err := stream.ReadSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		for session.Next() {
		}
		if err := session.Err(); !errors.As(err, new(*ProtocolError)) {
			t.Fatalf("expected ProtocolError, got %v", err)
		}
	})
}

// An attempt that times out before the response starts resets its request,
// even while the session waits to retry.
//
// spec: r1 T10
func TestAppendSessionTimeoutResetsRequestBeforeResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reset := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		// Never starts the response.
		select {
		case <-req.Context().Done():
			close(reset)
		case <-ctx.Done():
		}
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	client := newTestClient(t, &ClientOptions{
		Endpoints:      &Endpoints{Account: srv.URL, Basin: srv.URL},
		RequestTimeout: new(100 * time.Millisecond),
		RetryConfig:    &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(time.Minute), MaxBaseDelay: new(time.Minute)},
	})
	sessionCtx, abort := context.WithCancel(ctx)
	session, err := client.Basin("my-basin").Stream("s").AppendSession(sessionCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	defer abort()
	if _, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reset:
	case <-ctx.Done():
		t.Fatal("the timed-out request was not reset")
	}
}
