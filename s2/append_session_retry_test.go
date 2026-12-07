package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

type signalWriteCloser struct {
	err    error
	signal chan struct{}
}

func (w *signalWriteCloser) Write(p []byte) (int, error) {
	if w.signal != nil {
		select {
		case w.signal <- struct{}{}:
		default:
		}
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

func (w *signalWriteCloser) Close() error {
	return nil
}

type blockingClosedPipeWriter struct {
	started chan struct{}
	closed  chan struct{}
}

func (w *blockingClosedPipeWriter) Write(p []byte) (int, error) {
	if w.started != nil {
		select {
		case <-w.started:
		default:
			close(w.started)
		}
	}
	<-w.closed
	return 0, io.ErrClosedPipe
}

func (w *blockingClosedPipeWriter) Close() error {
	select {
	case <-w.closed:
	default:
		close(w.closed)
	}
	return nil
}

func newTestStreamClientForAppend(retryCfg *RetryConfig) *StreamClient {
	basin := &BasinClient{
		baseURL:     "http://example.com/v1",
		accessToken: "token",
		retryConfig: retryCfg,
	}
	return &StreamClient{
		name:        StreamName("test"),
		basinClient: basin,
	}
}

func newTransportSession(stream *StreamClient, writer io.WriteCloser) *transportAppendSession {
	return &transportAppendSession{
		streamClient:  stream,
		acksCh:        make(chan *AppendAck, 1),
		errorsCh:      make(chan error, 1),
		closed:        make(chan struct{}),
		requestWriter: writer,
	}
}

func TestTransportAppendSession_AppendInputReturnsRequestClosedOnConcurrentClose(t *testing.T) {
	stream := newTestStreamClientForAppend(defaultRetryConfig)
	writer := &blockingClosedPipeWriter{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	session := newTransportSession(stream, writer)

	done := make(chan error, 1)
	go func() {
		done <- session.appendInput(&AppendInput{
			Records: []AppendRecord{{Body: []byte("x")}},
		})
	}()

	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for append write to start")
	}

	if err := session.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, errAppendRequestClosed) {
			t.Fatalf("expected errAppendRequestClosed, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for append to exit after close")
	}
}

func TestTransportAppendSession_AppendInputPreservesWriteErrorsWhenOpen(t *testing.T) {
	stream := newTestStreamClientForAppend(defaultRetryConfig)
	writeErr := errors.New("boom")
	session := newTransportSession(stream, &signalWriteCloser{err: writeErr})

	err := session.appendInput(&AppendInput{
		Records: []AppendRecord{{Body: []byte("x")}},
	})
	if err == nil {
		t.Fatal("expected append error")
	}
	if isSessionClosed(err) {
		t.Fatalf("expected non-close error, got %v", err)
	}
	if !errors.Is(err, writeErr) {
		t.Fatalf("expected wrapped write error %v, got %v", writeErr, err)
	}
}

func TestAppendSession_RetryAfterSendError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       2,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	writeSignal := make(chan struct{}, 1)
	var secondSession *transportAppendSession
	factoryCalls := 0

	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		factoryCalls++
		var writer io.WriteCloser
		if factoryCalls == 1 {
			writer = &signalWriteCloser{err: errors.New("boom")}
		} else {
			writer = &signalWriteCloser{signal: writeSignal}
		}
		session := newTransportSession(stream, writer)
		if factoryCalls == 2 {
			secondSession = session
		}
		return session, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	future, err := session.submitAsync(input)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}

	select {
	case <-writeSignal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for retry write")
	}
	if secondSession == nil {
		t.Fatalf("expected second session to be created")
	}

	secondSession.acksCh <- &AppendAck{
		Start: StreamPosition{SeqNum: 0},
		End:   StreamPosition{SeqNum: 1},
		Tail:  StreamPosition{SeqNum: 1},
	}

	ack, err := ticket.Ack(ctx)
	if err != nil {
		t.Fatalf("ack failed: %v", err)
	}
	if ack.End.SeqNum-ack.Start.SeqNum != 1 {
		t.Fatalf("expected 1 record acked, got %d", ack.End.SeqNum-ack.Start.SeqNum)
	}
	if factoryCalls != 2 {
		t.Fatalf("expected 2 sessions, got %d", factoryCalls)
	}
}

func TestAppendSession_MaxAttemptsExhausted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       1,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(stream, &signalWriteCloser{err: errors.New("boom")}), nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}
	_, err = ticket.Ack(ctx)
	if err == nil {
		t.Fatalf("expected ack error")
	}
	// The final attempt's own error, not a wrapper (spec T1).
	var lost *ConnectionLostError
	if !errors.As(err, &lost) {
		t.Fatalf("expected the final attempt's ConnectionLostError, got %T: %v", err, err)
	}
	if want := "append_session (stream=test): connection lost"; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("expected the message to start with %q, got %q", want, err.Error())
	}

	// A later submit is refused with the session's failure (spec E6).
	future, err = session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("y")}}})
	if err == nil {
		_, err = future.Wait(ctx)
	}
	var closed *SessionClosedError
	if !errors.As(err, &closed) || closed.Failure() != S2Error(lost) {
		t.Fatalf("expected a SessionClosedError carrying the session's failure, got %v", err)
	}
	if want := "append_session (stream=test): session closed: connection lost"; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("expected the message to start with %q, got %q", want, err.Error())
	}
}

func TestAppendSession_CloseDrainsInflight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       2,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	writes := make(chan struct{}, 3)
	transport := newTransportSession(stream, &signalWriteCloser{signal: writes})

	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return transport, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}

	// Submit 3 batches
	var tickets [3]*Ticket
	for i := range 3 {
		future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatalf("submit %d failed: %v", i, err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatalf("wait %d failed: %v", i, err)
		}
		tickets[i] = ticket
	}
	for range tickets {
		select {
		case <-writes:
		case <-ctx.Done():
			t.Fatal("timed out waiting for all batches to be sent")
		}
	}

	// Start closing in background — should wait for drain
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- session.Close()
	}()

	// Close should NOT complete yet — inflight entries still pending
	select {
	case <-closeDone:
		t.Fatal("Close returned before inflight entries were drained")
	case <-time.After(50 * time.Millisecond):
	}

	// Send acks for all 3 batches
	for i := range 3 {
		transport.acksCh <- &AppendAck{
			Start: StreamPosition{SeqNum: uint64(i)},
			End:   StreamPosition{SeqNum: uint64(i + 1)},
			Tail:  StreamPosition{SeqNum: uint64(i + 1)},
		}
	}

	// All tickets should resolve
	for i := range 3 {
		ack, err := tickets[i].Ack(ctx)
		if err != nil {
			t.Fatalf("ack %d failed: %v", i, err)
		}
		if ack.Start.SeqNum != uint64(i) {
			t.Fatalf("ack %d: expected start seq %d, got %d", i, i, ack.Start.SeqNum)
		}
	}

	// Close should now complete
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not return after drain")
	}
}

func TestAppendSession_CloseRejectsNewSubmits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       2,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(stream, &signalWriteCloser{}), nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}

	// Close with nothing inflight — should return immediately
	if err := session.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	// Submit after close should fail
	_, err = session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if !isSessionClosed(err) {
		t.Fatalf("expected SessionClosedError after close, got %v", err)
	}
}

func TestAppendSession_CloseRejectsLateReservedEnqueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       2,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(stream, &signalWriteCloser{}), nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}

	prepared, size, err := prepareAppendInput(&AppendInput{
		Records: []AppendRecord{{Body: []byte("x")}},
	})
	if err != nil {
		t.Fatalf("prepare append input failed: %v", err)
	}

	if err := session.capacity.reserve(ctx, size); err != nil {
		t.Fatalf("reserve failed: %v", err)
	}
	defer session.capacity.release(size)

	if err := session.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	entry, err := session.enqueueReservedEntry(prepared, size)
	if !isSessionClosed(err) {
		t.Fatalf("expected SessionClosedError, got %v", err)
	}
	if entry != nil {
		t.Fatal("expected no entry to be returned after close")
	}

	session.inflightMu.RLock()
	queueLen := len(session.inflightQueue)
	session.inflightMu.RUnlock()
	if queueLen != 0 {
		t.Fatalf("expected empty inflight queue after rejected enqueue, got %d entries", queueLen)
	}
}

func TestAppendSession_CreateSubmitFutureReleasesCapacityWhenEnqueueRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	prepared, size, err := prepareAppendInput(&AppendInput{
		Records: []AppendRecord{{Body: []byte("x")}},
	})
	if err != nil {
		t.Fatalf("prepare append input failed: %v", err)
	}

	session := &AppendSession{
		streamClient: newTestStreamClientForAppend(defaultRetryConfig),
		capacity:     newCapacityTracker(1024),
		pumpCtx:      ctx,
		wakeup:       make(chan struct{}, 1),
	}
	session.closing.Store(true)

	future := session.createSubmitFuture(prepared, size)

	_, err = future.Wait(ctx)
	if !isSessionClosed(err) {
		t.Fatalf("expected SessionClosedError, got %v", err)
	}

	session.capacity.mu.Lock()
	curBytes := session.capacity.curBytes
	session.capacity.mu.Unlock()
	if curBytes != 0 {
		t.Fatalf("expected reserved capacity to be released, got bytes=%d", curBytes)
	}
}

func TestAppendSession_CloseDuringRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       3,
		MinBaseDelay:      Ptr(10 * time.Millisecond),
		MaxBaseDelay:      Ptr(10 * time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	factoryCalls := 0
	writeSignal := make(chan struct{}, 1)

	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		factoryCalls++
		if factoryCalls == 1 {
			// First session: write fails, triggers retry
			return newTransportSession(stream, &signalWriteCloser{err: errors.New("boom")}), nil
		}
		// Second session: write succeeds
		transport := newTransportSession(stream, &signalWriteCloser{signal: writeSignal})
		// Send ack asynchronously after write
		go func() {
			<-writeSignal
			transport.acksCh <- &AppendAck{
				Start: StreamPosition{SeqNum: 0},
				End:   StreamPosition{SeqNum: 1},
				Tail:  StreamPosition{SeqNum: 1},
			}
		}()
		return transport, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}

	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}

	// Close while retry is in progress — should wait for drain through retry
	done := make(chan error, 1)
	go func() { done <- session.Close() }()

	// Ack should resolve (retry succeeded, ack delivered)
	ack, err := ticket.Ack(ctx)
	if err != nil {
		t.Fatalf("ack failed: %v", err)
	}
	if ack.End.SeqNum != 1 {
		t.Fatalf("expected end seq 1, got %d", ack.End.SeqNum)
	}

	// Close should complete
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after retry + drain")
	}
}

func TestAppendSession_NoSideEffectsWithMatchSeqNumDoesNotRetryWhenEffectSignalled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       3,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	factoryCalls := 0
	writeSignal := make(chan struct{}, 1)
	var firstSession *transportAppendSession
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		factoryCalls++
		transport := newTransportSession(stream, &signalWriteCloser{signal: writeSignal})
		if factoryCalls == 1 {
			firstSession = transport
		}
		return transport, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	future, err := session.submitAsync(&AppendInput{
		Records:     []AppendRecord{{Body: []byte("x")}},
		MatchSeqNum: Uint64(0),
	})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}

	select {
	case <-writeSignal:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first write")
	}

	firstSession.errorsCh <- &ServerError{
		Message: "unavailable",
		Status:  503,
	}

	if _, err := ticket.Ack(ctx); err == nil {
		t.Fatalf("expected ack error")
	}
	if factoryCalls != 1 {
		t.Fatalf("expected 1 session attempt, got %d", factoryCalls)
	}
}

func TestAppendSession_NoSideEffectsRetriesWhenEffectNotSignalled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       3,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	factoryCalls := 0
	writeSignal := make(chan struct{}, 1)
	var secondSession *transportAppendSession

	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		factoryCalls++
		if factoryCalls == 1 {
			// Fail before any session/write exists: no effect signalled, retry is safe.
			return nil, &ServerError{Message: "connect failed", Status: 503}
		}
		transport := newTransportSession(stream, &signalWriteCloser{signal: writeSignal})
		secondSession = transport
		return transport, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	future, err := session.submitAsync(&AppendInput{
		Records:     []AppendRecord{{Body: []byte("x")}},
		MatchSeqNum: Uint64(0),
	})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}

	select {
	case <-writeSignal:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for retry write")
	}
	if secondSession == nil {
		t.Fatalf("expected second session to be created")
	}

	secondSession.acksCh <- &AppendAck{
		Start: StreamPosition{SeqNum: 0},
		End:   StreamPosition{SeqNum: 1},
		Tail:  StreamPosition{SeqNum: 1},
	}

	ack, err := ticket.Ack(ctx)
	if err != nil {
		t.Fatalf("ack failed: %v", err)
	}
	if ack.End.SeqNum-ack.Start.SeqNum != 1 {
		t.Fatalf("expected 1 record acked, got %d", ack.End.SeqNum-ack.Start.SeqNum)
	}
	if factoryCalls != 2 {
		t.Fatalf("expected 2 session attempts, got %d", factoryCalls)
	}
}

// Canceling the session context aborts it. A batch already written to the
// server may have been applied, so its error must not claim no side effects.
func TestAppendSession_AbortFailsSentBatchWithAbortedError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	stream := newTestStreamClientForAppend(retryCfg)
	writeSignal := make(chan struct{}, 1)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(stream, &signalWriteCloser{signal: writeSignal}), nil
	}

	sessionCtx, abort := context.WithCancel(ctx)
	session, err := withRetry(t, stream, retryCfg).AppendSession(sessionCtx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}
	select {
	case <-writeSignal:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the batch to be written")
	}

	abort()

	_, err = ticket.Ack(ctx)
	if err == nil {
		t.Fatal("expected ack error after abort")
	}
	var aborted *AbortedError
	if !errors.As(err, &aborted) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected AbortedError wrapping context.Canceled, got %v", err)
	}
	if hasNoSideEffects(err) {
		t.Fatalf("sent batch reported as side-effect free after abort: %v", err)
	}
	if err := session.Close(); !errors.As(err, &aborted) {
		t.Fatalf("expected Close to return the abort, got %v", err)
	}
}

// A definite error is retried under the no-side-effects policy even when a
// later batch without MatchSeqNum was already sent: the server guarantees
// nothing unacknowledged on that request became durable.
//
// spec: r1 T2c
func TestAppendSessionNoSideEffectsRetriesDefiniteErrorWithPipelinedBatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       3,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	writeSignal := make(chan struct{}, 4)
	transports := make(chan *transportAppendSession, 3)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: writeSignal})
		transport.acksCh = make(chan *AppendAck, 2)
		transports <- transport
		return transport, nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("append session failed: %v", err)
	}
	defer session.Close()

	tickets := make([]*Ticket, 0, 2)
	for _, input := range []*AppendInput{
		{Records: []AppendRecord{{Body: []byte("head")}}, MatchSeqNum: Uint64(0)},
		{Records: []AppendRecord{{Body: []byte("tail")}}},
	} {
		future, err := session.submitAsync(input)
		if err != nil {
			t.Fatalf("submit failed: %v", err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatalf("wait for submit failed: %v", err)
		}
		tickets = append(tickets, ticket)
	}
	awaitWrites := func() {
		t.Helper()
		for i := range 2 {
			select {
			case <-writeSignal:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for write %d", i+1)
			}
		}
	}

	awaitWrites()
	(<-transports).errorsCh <- &ServerError{Message: "rate limited", Status: 429, Code: "rate_limited"}

	awaitWrites()
	second := <-transports
	for seqNum := range uint64(2) {
		second.acksCh <- &AppendAck{
			Start: StreamPosition{SeqNum: seqNum},
			End:   StreamPosition{SeqNum: seqNum + 1},
			Tail:  StreamPosition{SeqNum: seqNum + 1},
		}
	}
	for i, ticket := range tickets {
		if _, err := ticket.Ack(ctx); err != nil {
			t.Fatalf("batch %d was not retried: %v", i, err)
		}
	}
}

func TestAppendSession_HandleSessionErrorIsIdempotentAcrossConcurrentCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       5,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(stream, &signalWriteCloser{}), nil
	}

	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("AppendSession: %v", err)
	}
	defer session.Close()
	defer session.pumpCancel()

	failed := newTransportSession(stream, &signalWriteCloser{})
	session.sessionMu.Lock()
	session.currentSession = failed
	session.sessionMu.Unlock()
	// An idle session's failure uses no budget, so give it a batch.
	session.inflightMu.Lock()
	session.inflightQueue = append(session.inflightQueue, &inflightEntry{
		input:         &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}},
		expectedCount: 1,
		resultCh:      make(chan *inflightResult, 1),
		settled:       make(chan struct{}),
	})
	session.inflightMu.Unlock()

	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	transportErr := errors.New("transport boom")

	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			session.handleSessionError(failed, transportErr)
		}()
	}
	close(start)
	wg.Wait()

	session.stateMu.RLock()
	got := session.currentAttempt
	session.stateMu.RUnlock()
	if got != 1 {
		t.Fatalf("one logical failure should bump currentAttempt by 1, got %d after %d concurrent reports", got, callers)
	}

	session.sessionMu.RLock()
	current := session.currentSession
	session.sessionMu.RUnlock()
	if current != nil {
		t.Fatalf("expected currentSession cleared after claim, still %p", current)
	}
}

func TestAppendSession_IgnoresTimeoutAfterTransportFailure(t *testing.T) {
	for _, policy := range []AppendRetryPolicy{AppendRetryPolicyAll, AppendRetryPolicyNoSideEffects} {
		t.Run(string(policy), func(t *testing.T) {
			session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
				MaxAttempts:       3,
				MinBaseDelay:      Ptr(time.Millisecond),
				MaxBaseDelay:      Ptr(time.Millisecond),
				AppendRetryPolicy: policy,
			}, 1)

			session.handleSessionError(transport, &ServerError{
				Status: 429, Code: "rate_limited",
			})
			session.handleSessionError(nil, &TimeoutError{Message: "timed out"})

			if session.currentAttempt != 1 {
				t.Errorf("expected one retry attempt, got %d", session.currentAttempt)
			}
			if session.closed || len(session.inflightQueue) != 1 {
				t.Errorf("expected open session with pending append, got closed=%t pending=%d",
					session.closed, len(session.inflightQueue))
			}
			select {
			case result := <-entries[0].resultCh:
				t.Errorf("append completed before retry: %v", result.err)
			default:
			}
		})
	}
}

func TestAppendSession_WriteUnblockedByTerminalErrorUsesServerError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       5,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	stream := newTestStreamClientForAppend(retryCfg)
	writer := &blockingClosedPipeWriter{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	failed := newTransportSession(stream, writer)
	session := &AppendSession{
		streamClient:   stream,
		options:        &AppendSessionOptions{},
		capacity:       newCapacityTracker(1024),
		sessionRefs:    make(map[*transportAppendSession]int),
		currentSession: failed,
		pumpCtx:        ctx,
		pumpCancel:     cancel,
		closeDone:      make(chan struct{}),
		wakeup:         make(chan struct{}, 1),
	}
	entry := &inflightEntry{
		input:         &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}},
		expectedCount: 1,
		meteredBytes:  1,
		resultCh:      make(chan *inflightResult, 1),
		settled:       make(chan struct{}),
	}
	session.inflightQueue = []*inflightEntry{entry}

	done := make(chan struct{})
	go func() {
		session.submitInflightBatches()
		close(done)
	}()
	// The reader ends the attempt with the error the transport reported.
	go session.readAcks(failed)

	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for append write to start")
	}

	terminalErr := &ServerError{
		Message: "bad request",
		Status:  400,
	}
	failed.reportError(terminalErr)
	if err := failed.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for submitInflightBatches to return")
	}

	select {
	case result := <-entry.resultCh:
		if result == nil || result.err == nil {
			t.Fatalf("expected terminal error result, got %#v", result)
		}
		var s2Err *ServerError
		if !errors.As(result.err, &s2Err) || s2Err.Status != 400 {
			t.Fatalf("expected terminal ServerError status 400, got %v", result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for inflight entry to fail")
	}

	session.stateMu.RLock()
	attempt := session.currentAttempt
	session.stateMu.RUnlock()
	if attempt != 0 {
		t.Fatalf("non-retryable terminal error should not consume a retry attempt, got %d", attempt)
	}
}

// spec: r1 T6
func TestAppendSession_PersistentDrainExhaustsRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       3,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}
	stream := newTestStreamClientForAppend(retryCfg)
	var requests atomic.Int32
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		requests.Add(1)
		transport := newTransportSession(stream, &signalWriteCloser{})
		transport.reportError(&ServerError{Status: 503, Code: "server_draining"})
		return transport, nil
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ticket.Ack(ctx); !isServerDraining(err) {
		t.Fatalf("expected the drain error once retries ran out, got %v", err)
	}
	if got := requests.Load(); got != int32(retryCfg.MaxAttempts) {
		t.Fatalf("expected %d requests, got %d", retryCfg.MaxAttempts, got)
	}
	for range 2 {
		if err := session.Close(); !isServerDraining(err) {
			t.Fatalf("expected Close to return the session's failure, got %v", err)
		}
	}
}

func TestAppendSession_NoSideEffectsRetriesRefusedConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{
		MaxAttempts:       2,
		MinBaseDelay:      Ptr(time.Millisecond),
		MaxBaseDelay:      Ptr(time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
	}
	stream := newTestStreamClientForAppend(retryCfg)
	writes := make(chan struct{}, 2)
	transports := make(chan *transportAppendSession, 2)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
		transports <- transport
		return transport, nil
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}

	next := func() *transportAppendSession {
		select {
		case transport := <-transports:
			<-writes
			return transport
		case <-ctx.Done():
			t.Fatal("batch was not retried on a new request")
			return nil
		}
	}
	// The batch was handed to the request body, but the connection was
	// refused, so none of it left the client.
	next().reportError(transportError(context.Background(), dialRefusedError(), "append session"))
	next().acksCh <- &AppendAck{
		Start: StreamPosition{SeqNum: 0},
		End:   StreamPosition{SeqNum: 1},
		Tail:  StreamPosition{SeqNum: 1},
	}
	if _, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("expected the batch to be retried after a refused connection, got %v", err)
	}
}

func TestAppendSession_ProtocolErrorsDoNotRetry(t *testing.T) {
	oversizedPayload := make([]byte, internalframing.MaxDecompressedSize+1)

	tests := []struct {
		name   string
		status int
		body   []byte
	}{
		{
			name:   "oversized s2s frame header",
			status: http.StatusOK,
			body:   []byte{0xFF, 0xFF, 0xFF, 0x00},
		},
		{
			name:   "terminal frame with 2xx status",
			status: http.StatusOK,
			body:   internalframing.CreateFrameWithStatus(nil, true, internalframing.CompressionNone, http.StatusOK),
		},
		{
			name:   "invalid protobuf AppendAck",
			status: http.StatusOK,
			body:   internalframing.CreateFrame([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, false, internalframing.CompressionNone),
		},
		{
			name:   "oversized compressed ack frame",
			status: http.StatusOK,
			body:   internalframing.CreateFrame(oversizedPayload, false, internalframing.CompressionGzip),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			var requests atomic.Int32
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests.Add(1)
				if req.Body != nil {
					// Read the batch frame before answering 200 so the batch is
					// in flight when the malformed response arrives.
					buf := make([]byte, 1)
					_, _ = req.Body.Read(buf)
					go func() {
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
					}()
				}
				return &http.Response{
					StatusCode: tt.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(tt.body)),
					Request:    req,
				}, nil
			})

			retryCfg := &RetryConfig{
				MaxAttempts:       3,
				MinBaseDelay:      Ptr(time.Millisecond),
				MaxBaseDelay:      Ptr(time.Millisecond),
				AppendRetryPolicy: AppendRetryPolicyAll,
			}
			basin := &BasinClient{
				baseURL:     "http://example.com/v1",
				accessToken: "token",
				retryConfig: retryCfg,
			}
			basin.client = &Client{streamingClient: &http.Client{Transport: rt}}
			stream := &StreamClient{name: StreamName("test"), basinClient: basin}

			session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := future.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ticket.Ack(ctx)
			var protoErr *ProtocolError
			if !errors.As(err, &protoErr) {
				t.Fatalf("expected ProtocolError, got %v", err)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("expected protocol error not to retry, got %d requests", got)
			}
		})
	}
}

func TestAppendSession_OverlappingAckIsProtocolError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	retryCfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	stream := newTestStreamClientForAppend(retryCfg)
	writes := make(chan struct{}, 4)
	transports := make(chan *transportAppendSession, 1)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		tr := newTransportSession(stream, &signalWriteCloser{signal: writes})
		transports <- tr
		return tr, nil
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	f1, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}, {Body: []byte("b")}, {Body: []byte("c")}}})
	if err != nil {
		t.Fatal(err)
	}
	t1, err := f1.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tr := <-transports
	<-writes
	tr.acksCh <- &AppendAck{Start: StreamPosition{SeqNum: 0}, End: StreamPosition{SeqNum: 3}, Tail: StreamPosition{SeqNum: 3}}
	if _, err := t1.Ack(ctx); err != nil {
		t.Fatalf("first ack failed: %v", err)
	}

	f2, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("d")}, {Body: []byte("e")}, {Body: []byte("f")}}})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := f2.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	<-writes
	// [2, 5) overlaps the earlier [0, 3).
	tr.acksCh <- &AppendAck{Start: StreamPosition{SeqNum: 2}, End: StreamPosition{SeqNum: 5}, Tail: StreamPosition{SeqNum: 5}}
	_, err = t2.Ack(ctx)
	var protoErr *ProtocolError
	if !errors.As(err, &protoErr) {
		t.Fatalf("expected ProtocolError on overlapping ack, got %v", err)
	}
}

func TestAppendSessionUploadStallTimesOut(t *testing.T) {
	// The server never reads the request body, so writing the batch blocks.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	stream := newFrameServedStreamClient(rt)
	stream.basinClient.requestTimeout = 50 * time.Millisecond
	cfg := &RetryConfig{MaxAttempts: 1, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	session, err := withRetry(t, stream, cfg).AppendSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open append session: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatalf("wait for submit: %v", err)
	}
	_, err = ticket.Ack(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		// Closing a hung session would hang too.
		t.Fatal("append session hung on a stalled upload")
	}
	closeErr := session.Close()
	// Because the server never read req.Body, the batch was never sent:
	// the ticket fails with SessionClosedError wrapping TimeoutError while
	// Close reports the session's TimeoutError (spec A6a).
	var closedErr *SessionClosedError
	var timeoutErr *TimeoutError
	if !errors.As(err, &closedErr) || !errors.As(closedErr.Failure(), &timeoutErr) {
		t.Fatalf("expected SessionClosedError wrapping TimeoutError, got %v", err)
	}
	if !errors.As(closeErr, &timeoutErr) {
		t.Fatalf("expected Close to return TimeoutError, got %v", closeErr)
	}
}

// A batch whose bytes were never read by the transport is not in flight:
// an indefinite pre-send timeout retries under AppendRetryPolicyNoSideEffects,
// and a pre-send connection loss is definite (HasNoSideEffects() == true).
//
// spec: r1 T2c, E3, A6a
func TestAppendSessionPreSendFailuresAreUnsent(t *testing.T) {
	t.Run("timeout retries under noSideEffects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const requestTimeout = 50 * time.Millisecond
			var attempts atomic.Int32
			ackBytes, err := proto.Marshal(&pb.AppendAck{
				Start: &pb.StreamPosition{SeqNum: 0},
				End:   &pb.StreamPosition{SeqNum: 1},
				Tail:  &pb.StreamPosition{SeqNum: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					// Never read req.Body: time out before any byte leaves the SDK.
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				buf := make([]byte, 1)
				_, _ = req.Body.Read(buf)
				go func() {
					_, _ = io.Copy(io.Discard, req.Body)
					_ = req.Body.Close()
				}()
				body := io.NopCloser(bytes.NewReader(internalframing.CreateFrame(ackBytes, false, internalframing.CompressionNone)))
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
			})
			stream := newFrameServedStreamClient(rt)
			stream.basinClient.requestTimeout = requestTimeout
			cfg := &RetryConfig{
				MaxAttempts:       2,
				MinBaseDelay:      Ptr(time.Millisecond),
				MaxBaseDelay:      Ptr(time.Millisecond),
				AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session, err := withRetry(t, stream, cfg).AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			ack, err := ticket.Ack(ctx)
			if err != nil || ack == nil || ack.End.SeqNum != 1 {
				t.Fatalf("got ack %+v, err %v; want seq_num 1 after pre-send retry", ack, err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
		})
	})

	t.Run("pre-send connection loss is definite", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				// Fail before reading any byte from req.Body.
				return nil, io.ErrUnexpectedEOF
			})
			stream := newFrameServedStreamClient(rt)
			cfg := &RetryConfig{MaxAttempts: 1}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session, err := withRetry(t, stream, cfg).AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			_, ticketErr := ticket.Ack(ctx)
			closeErr := session.Close()

			var lost *ConnectionLostError
			if !errors.As(closeErr, &lost) || !lost.HasNoSideEffects() {
				t.Fatalf("Close returned %T (%v), HasNoSideEffects=%v; want definite ConnectionLostError", closeErr, closeErr, lost != nil && lost.HasNoSideEffects())
			}
			// A definite error on the oldest pending batch settles that batch
			// with the definite error itself (spec A6a).
			var ticketLost *ConnectionLostError
			if !errors.As(ticketErr, &ticketLost) || !ticketLost.HasNoSideEffects() {
				t.Fatalf("ticket.Ack returned %T (%v), want definite ConnectionLostError", ticketErr, ticketErr)
			}
		})
	})
}

// stallAfterFirstWrite accepts the first write and blocks later ones until
// closed, like a server that stops reading after the first batch.
type stallAfterFirstWrite struct {
	writes    atomic.Int32
	firstDone chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func (w *stallAfterFirstWrite) Write(p []byte) (int, error) {
	if w.writes.Add(1) == 1 {
		close(w.firstDone)
		return len(p), nil
	}
	<-w.closed
	return 0, io.ErrClosedPipe
}

func (w *stallAfterFirstWrite) Close() error {
	w.closeOnce.Do(func() { close(w.closed) })
	return nil
}

func TestAppendSessionUploadStallTimesOutAfterEarlierAck(t *testing.T) {
	const requestTimeout = 100 * time.Millisecond
	cfg := &RetryConfig{MaxAttempts: 1, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	stream := newTestStreamClientForAppend(cfg)
	stream.basinClient.requestTimeout = requestTimeout
	writer := &stallAfterFirstWrite{firstDone: make(chan struct{}), closed: make(chan struct{})}
	transport := newTransportSession(stream, writer)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return transport, nil
	}

	session, err := withRetry(t, stream, cfg).AppendSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open append session: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	submit := func() *Ticket {
		future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatalf("wait for submit: %v", err)
		}
		return ticket
	}
	first, second := submit(), submit()

	// The first batch is acked; the second stays stuck in its upload.
	<-writer.firstDone
	time.Sleep(requestTimeout / 2)
	transport.acksCh <- &AppendAck{Start: StreamPosition{SeqNum: 0}, End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
	if _, err := first.Ack(ctx); err != nil {
		t.Fatalf("first batch: %v", err)
	}

	_, err = second.Ack(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		// Closing a hung session would hang too.
		t.Fatal("append session hung on a stalled upload")
	}
	_ = session.Close()
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("expected TimeoutError, got %v", err)
	}
}

// The ack timer times only the oldest pending batch, from when it became
// oldest: a batch waiting behind a slow one gets the full timeout once the
// slow one is acked. A batch that is never acked fails with TimeoutError.
//
// spec: r1 T7c
func TestAppendSessionAckTimerTimesOldestBatch(t *testing.T) {
	synctest.Test(t, testAppendSessionAckTimerTimesOldestBatch)
}

func testAppendSessionAckTimerTimesOldestBatch(t *testing.T) {
	const requestTimeout = 400 * time.Millisecond
	cfg := &RetryConfig{MaxAttempts: 1, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	stream := newTestStreamClientForAppend(cfg)
	stream.basinClient.requestTimeout = requestTimeout
	writes := make(chan struct{}, 3)
	transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
	transport.acksCh = make(chan *AppendAck, 3)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return transport, nil
	}
	session, err := withRetry(t, stream, cfg).AppendSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open append session: %v", err)
	}
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	submit := func() *Ticket {
		future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatalf("wait for submit: %v", err)
		}
		select {
		case <-writes:
		case <-ctx.Done():
			t.Fatal("batch was not sent")
		}
		return ticket
	}
	ack := func(seqNum uint64) *AppendAck {
		return &AppendAck{Start: StreamPosition{SeqNum: seqNum}, End: StreamPosition{SeqNum: seqNum + 1}, Tail: StreamPosition{SeqNum: seqNum + 1}}
	}

	first, second := submit(), submit()
	// The second batch is acked more than requestTimeout after it was sent,
	// but less than requestTimeout after it became oldest.
	time.Sleep(requestTimeout * 5 / 8)
	transport.acksCh <- ack(0)
	if _, err := first.Ack(ctx); err != nil {
		t.Fatalf("first batch: %v", err)
	}
	time.Sleep(requestTimeout * 5 / 8)
	transport.acksCh <- ack(1)
	if _, err := second.Ack(ctx); err != nil {
		t.Fatalf("second batch: %v", err)
	}

	third := submit()
	sent := time.Now()
	_, err = third.Ack(ctx)
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("expected TimeoutError for the unacked batch, got %v", err)
	}
	if elapsed := time.Since(sent); elapsed != requestTimeout {
		t.Fatalf("unacked batch timed out after %v, want its own timeout of %v", elapsed, requestTimeout)
	}
}

// A request that ended without an error, but before readAcks saw the end,
// is retried on a new request rather than failing the session.
func TestAppendSession_WriteToEndedRequestRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)})
	requests := 0
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		requests++
		writes := make(chan struct{}, 1)
		transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
		if requests == 1 {
			transport.Close()
		} else {
			go func() {
				<-writes
				transport.acksCh <- &AppendAck{Start: StreamPosition{SeqNum: 0}, End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
			}()
		}
		return transport, nil
	}
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("expected the batch to be retried on a new request, got %v", err)
	}
}

// spec: r1 A8c
func TestAppendSession_AbortClosesOnUnsentBatch(t *testing.T) {
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(10 * time.Second), MaxBaseDelay: Ptr(10 * time.Second)})
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return nil, &ServerError{Status: 503, Code: "unavailable", Message: "try later"}
	}
	ctx, abort := context.WithCancel(context.Background())
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := future.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Abort while the batch, never sent, waits out the backoff.
	deadline := time.Now().Add(2 * time.Second)
	for {
		session.stateMu.RLock()
		backingOff := !session.retryAt.IsZero()
		session.stateMu.RUnlock()
		if backingOff {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not back off")
		}
		time.Sleep(time.Millisecond)
	}
	abort()

	_, err = ticket.Ack(context.Background())
	var closed *SessionClosedError
	if !errors.As(err, &closed) || !isAborted(closed.Failure(), context.Canceled) {
		t.Fatalf("expected a SessionClosedError whose failure is the abort, got %v", err)
	}
	if want := "append_session (stream=test): session closed: aborted: context canceled"; err.Error() != want {
		t.Fatalf("message: got %q, want %q", err.Error(), want)
	}
}

// A batch's wrapper error names the session too (spec E7).
func TestAppendSession_IndefiniteOutcomeNamesTheSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)})
	requests := 0
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		requests++
		transport := newTransportSession(stream, &signalWriteCloser{})
		failure := error(makeConnectionLostError(io.ErrUnexpectedEOF, "append session"))
		if requests > 1 {
			failure = &ServerError{Status: 403, Code: "permission_denied", Message: "no"}
		}
		go func() {
			time.Sleep(20 * time.Millisecond)
			transport.reportError(failure)
		}()
		return transport, nil
	}
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := future.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, ackErr := ticket.Ack(ctx)
	closeErr := session.Close()
	for _, err := range []error{ackErr, closeErr} {
		var indefinite *IndefiniteAppendError
		if !errors.As(err, &indefinite) || !strings.HasPrefix(err.Error(), "append_session (stream=test) after 2 attempts: append may have taken effect") {
			t.Fatalf("expected a labeled IndefiniteAppendError, got %v", err)
		}
	}
}

// An append fails with ProtocolError on an ack that is missing a position,
// disagrees with the batch, or, on a session, goes back from the previous
// ack (spec A1).
//
// spec: r1 A1
func TestAppendRejectsInvalidAcks(t *testing.T) {
	pos := func(seq, ts uint64) *pb.StreamPosition { return &pb.StreamPosition{SeqNum: seq, Timestamp: ts} }
	unary := map[string]struct {
		ack   *pb.AppendAck
		input *AppendInput
	}{
		"missing tail":             {&pb.AppendAck{Start: pos(0, 0), End: pos(1, 0)}, &AppendInput{Records: []AppendRecord{{}}}},
		"wrong match_seq_num":      {&pb.AppendAck{Start: pos(4, 0), End: pos(5, 0), Tail: pos(5, 0)}, &AppendInput{Records: []AppendRecord{{}}, MatchSeqNum: Uint64(3)}},
		"tail before end":          {&pb.AppendAck{Start: pos(0, 0), End: pos(2, 0), Tail: pos(1, 0)}, &AppendInput{Records: []AppendRecord{{}, {}}}},
		"one record, two times":    {&pb.AppendAck{Start: pos(0, 1), End: pos(1, 2), Tail: pos(1, 2)}, &AppendInput{Records: []AppendRecord{{}}}},
		"end before start time":    {&pb.AppendAck{Start: pos(0, 5), End: pos(2, 4), Tail: pos(2, 4)}, &AppendInput{Records: []AppendRecord{{}, {}}}},
		"tail time differs at end": {&pb.AppendAck{Start: pos(0, 1), End: pos(1, 1), Tail: pos(1, 2)}, &AppendInput{Records: []AppendRecord{{}}}},
		"too few records":          {&pb.AppendAck{Start: pos(0, 0), End: pos(1, 0), Tail: pos(1, 0)}, &AppendInput{Records: []AppendRecord{{}, {}}}},
		"tail time before end":     {&pb.AppendAck{Start: pos(0, 0), End: pos(2, 5), Tail: pos(3, 4)}, &AppendInput{Records: []AppendRecord{{}, {}}}},
	}
	for name, tc := range unary {
		t.Run(name, func(t *testing.T) {
			body, err := proto.Marshal(tc.ack)
			if err != nil {
				t.Fatal(err)
			}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: req}, nil
			})
			_, err = newTestStreamClientWithTransport(rt).Append(context.Background(), tc.input)
			if !errors.As(err, new(*ProtocolError)) {
				t.Fatalf("expected ProtocolError, got %v", err)
			}
		})
	}

	for name, second := range map[string]*AppendAck{
		"session tail goes back":                 {Start: StreamPosition{SeqNum: 1, Timestamp: 10}, End: StreamPosition{SeqNum: 2, Timestamp: 10}, Tail: StreamPosition{SeqNum: 5, Timestamp: 20}},
		"session tail time goes back":            {Start: StreamPosition{SeqNum: 1, Timestamp: 10}, End: StreamPosition{SeqNum: 2, Timestamp: 10}, Tail: StreamPosition{SeqNum: 9, Timestamp: 15}},
		"session start time before previous end": {Start: StreamPosition{SeqNum: 1, Timestamp: 9}, End: StreamPosition{SeqNum: 2, Timestamp: 9}, Tail: StreamPosition{SeqNum: 9, Timestamp: 20}},
	} {
		t.Run(name, func(t *testing.T) { checkSecondSessionAck(t, second) })
	}
}

// checkSecondSessionAck sends two one-record batches on a session, acks the
// first at seq_num 0, timestamp 10, with tail (9, 20), and expects second, the
// ack for the next batch, to fail with ProtocolError.
func checkSecondSessionAck(t *testing.T, secondAck *AppendAck) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	retryCfg := &RetryConfig{MaxAttempts: 1}
	stream := newTestStreamClientForAppend(retryCfg)
	transports := make(chan *transportAppendSession, 1)
	written := make(chan struct{}, 2)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: written})
		transports <- transport
		return transport, nil
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	submit := func() *Ticket {
		future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{}}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-written:
		case <-ctx.Done():
			t.Fatal("batch was never written")
		}
		return ticket
	}
	first := submit()
	transport := <-transports
	transport.acksCh <- &AppendAck{Start: StreamPosition{SeqNum: 0, Timestamp: 10}, End: StreamPosition{SeqNum: 1, Timestamp: 10}, Tail: StreamPosition{SeqNum: 9, Timestamp: 20}}
	if _, err := first.Ack(ctx); err != nil {
		t.Fatalf("first ack: %v", err)
	}
	second := submit()
	transport.acksCh <- secondAck
	if _, err := second.Ack(ctx); !errors.As(err, new(*ProtocolError)) {
		t.Fatalf("expected ProtocolError, got %v", err)
	}
}
