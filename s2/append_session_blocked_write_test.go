package s2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// newStalledAppendStream returns a stream whose server answers 200 and never
// reads the request body, so writes block once the flow-control window fills.
// The returned channel is closed once the server has the request.
func newStalledAppendStream(t *testing.T) (*StreamClient, <-chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	received := make(chan struct{})
	var receivedOnce sync.Once
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedOnce.Do(func() { close(received) })
		w.WriteHeader(http.StatusOK)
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
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	client := newTestClient(t, &ClientOptions{
		Endpoints:      &Endpoints{Account: server.URL, Basin: server.URL},
		RequestTimeout: new(time.Minute),
		RetryConfig:    &RetryConfig{MaxAttempts: new(1)},
	})
	t.Cleanup(func() { _ = client.Close() })
	return client.Basin("my-basin").Stream("s"), received
}

// abortWhenBlocked cancels the session's context once the server has the
// request and the first batch has had time to fill the flow-control window.
func abortWhenBlocked(t *testing.T, received <-chan struct{}, cancel context.CancelFunc) {
	t.Helper()
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never got the request")
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
}

func largeRecord() AppendRecord {
	return AppendRecord{Body: make([]byte, 900*1024)}
}

// endedByAbort reports whether err is how an abort settles a batch: aborted
// if it was sent, session closed if not.
func endedByAbort(err error) bool {
	var aborted *AbortedError
	return errors.As(err, &aborted) || isSessionClosed(err)
}

func closeWithin(t *testing.T, name string, closeFn func() error) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = closeFn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s hung after the abort", name)
	}
}

// spec: r1 A8c, T10
func TestAppendSessionAbortEndsBlockedWrite(t *testing.T) {
	stream, received := newStalledAppendStream(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tickets := make([]*Ticket, 0, 4)
	for range 4 {
		ticket, err := session.Submit(context.Background(), &AppendInput{Records: []AppendRecord{largeRecord()}})
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, ticket)
	}
	abortWhenBlocked(t, received, cancel)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	for i, ticket := range tickets {
		_, err := ticket.Ack(waitCtx)
		var aborted *AbortedError
		if i == 0 && !errors.As(err, &aborted) {
			t.Errorf("sent batch: got %v, want an AbortedError", err)
		}
		if !endedByAbort(err) {
			t.Errorf("batch %d: got %v, want an AbortedError or a SessionClosedError", i, err)
		}
	}
	if waitCtx.Err() != nil {
		t.Fatalf("batches did not settle after the abort")
	}
	if session.State().Status == AppendSessionStatusOpen {
		t.Error("session is still open after the abort")
	}
	if _, err := session.Submit(waitCtx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}); !isSessionClosed(err) {
		t.Errorf("Submit after the abort: got %v, want a SessionClosedError", err)
	}
	closeWithin(t, "Close", session.Close)
}

// spec: r1 A8c
func TestProducerAbortEndsBlockedWrite(t *testing.T) {
	stream, received := newStalledAppendStream(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	producer, err := stream.Producer(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tickets := make([]*RecordTicket, 0, 3)
	for range 3 {
		ticket, err := producer.Submit(context.Background(), largeRecord())
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, ticket)
	}
	abortWhenBlocked(t, received, cancel)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	for i, ticket := range tickets {
		_, err := ticket.Ack(waitCtx)
		var aborted *AbortedError
		if i == 0 && !errors.As(err, &aborted) {
			t.Errorf("sent record: got %v, want an AbortedError", err)
		}
		if !endedByAbort(err) {
			t.Errorf("record %d: got %v, want an AbortedError or a SessionClosedError", i, err)
		}
	}
	if waitCtx.Err() != nil {
		t.Fatalf("records did not settle after the abort")
	}
	closeWithin(t, "Close", producer.Close)
}
