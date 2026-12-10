package s2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"
)

// A Submit canceled while it waits behind another frees its batch at once,
// rather than holding it until the submissions ahead of it finish.
//
// spec: r1 A4a, T8
func TestCanceledSubmitFreesItsBatch(t *testing.T) {
	// The server reads batches but never acks them, so capacity stays full.
	// Requests that start once the test is over fail, so none is left
	// running.
	var server sync.WaitGroup
	var serverMu sync.Mutex
	stopped := false
	t.Cleanup(func() {
		serverMu.Lock()
		stopped = true
		serverMu.Unlock()
		server.Wait()
	})
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		serverMu.Lock()
		defer serverMu.Unlock()
		if stopped {
			return nil, errors.New("test is over")
		}
		body, writer := io.Pipe()
		server.Go(func() {
			_, _ = io.Copy(io.Discard, req.Body)
			<-req.Context().Done()
			_ = writer.CloseWithError(req.Context().Err())
		})
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	client.streamingClient = &http.Client{Transport: rt}
	ctx, abort := context.WithCancel(context.Background())
	session, err := client.Basin("my-basin").Stream("s").AppendSession(ctx, &AppendSessionOptions{MaxUnackedBytes: new(uint64(minInflightBytes))})
	if err != nil {
		t.Fatal(err)
	}
	// Aborting ends every wait; then the pump and the waiters' goroutines
	// finish before the test does.
	var head sync.WaitGroup
	var thirdDone <-chan struct{}
	defer func() {
		abort()
		head.Wait()
		<-session.pumpDone
		if thirdDone != nil {
			<-thirdDone
		}
	}()
	batch := func() *AppendInput {
		return &AppendInput{Records: []AppendRecord{{Body: make([]byte, 600<<10)}}}
	}

	// The first batch fills most of the capacity, so the second waits for it.
	if _, err := session.Submit(ctx, batch()); err != nil {
		t.Fatal(err)
	}
	session.submitMu.Lock()
	firstTail := session.submitTail
	session.submitMu.Unlock()
	head.Go(func() { _, _ = session.Submit(ctx, batch()) })
	queuedBy := time.Now().Add(2 * time.Second)
	for {
		session.submitMu.Lock()
		queued := session.submitTail != firstTail
		session.submitMu.Unlock()
		if queued {
			break
		}
		if time.Now().After(queuedBy) {
			t.Fatal("the second batch never started waiting")
		}
		time.Sleep(time.Millisecond)
	}

	// The third waits behind the second, and the test keeps no reference to
	// its batch. Cancel its wait.
	held, future := func() (weak.Pointer[AppendInput], *submitFuture) {
		third := batch()
		size, err := validateAppendInput(third)
		if err != nil {
			t.Fatal(err)
		}
		return weak.Make(third), session.createSubmitFuture(third, size)
	}()
	session.submitMu.Lock()
	thirdDone = session.submitTail
	session.submitMu.Unlock()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := future.Wait(canceled); !errors.As(err, new(*AbortedError)) {
		t.Fatalf("got %v, want an AbortedError", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for held.Value() != nil {
		if time.Now().After(deadline) {
			t.Fatal("the canceled batch is still held while the batch ahead of it waits")
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
}
