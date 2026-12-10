package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"testing"
	"time"
)

// A batch sent only on an attempt that failed definitely was not appended,
// so an abort during the backoff closes the session on it (spec A6a).
func TestAppendSession_AbortAfterDefiniteFailureClosesOnSentBatch(t *testing.T) {
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(10 * time.Second), MaxBaseDelay: new(10 * time.Second)})
	requests := 0
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		requests++
		writes := make(chan struct{}, 1)
		transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
		go func() {
			<-writes
			time.Sleep(10 * time.Millisecond)
			transport.reportError(&ServerError{Status: 503, Code: "server_draining", Message: "draining"})
		}()
		return transport, nil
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
	if !errors.As(err, &closed) {
		t.Fatalf("expected SessionClosedError, got %T: %v", err, err)
	}
}

// An abort cancels the request, which the transport reports as an error;
// the batch still fails with the abort, not that error (spec A8c).
func TestAppendSession_AbortIsNotReportedAsTransportError(t *testing.T) {
	for range 50 {
		stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(1)})
		writes := make(chan struct{}, 1)
		stream.appendSessionFactory = func(ctx context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
			context.AfterFunc(ctx, func() {
				transport.reportError(makeConnectionLostError(ctx.Err(), "append session"))
			})
			return transport, nil
		}
		ctx, abort := context.WithCancel(context.Background())
		session, _ := stream.AppendSession(ctx, nil)
		future, _ := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
		ticket, _ := future.Wait(context.Background())
		<-writes
		abort()
		_, err := ticket.Ack(context.Background())
		closeErr := session.Close()
		var aborted *AbortedError
		if !errors.As(err, &aborted) || !errors.As(closeErr, &aborted) {
			t.Fatalf("expected AbortedError, got ack %v and close %v", err, closeErr)
		}
	}
}

// A connection that breaks mid-response with a TLS record error after the
// batch was written may have appended it; a later 412 must be wrapped.
func TestAppendSession_TLSErrorAfterWriteMarksUncertainty(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)})
	requests := 0
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		requests++
		writes := make(chan struct{}, 1)
		transport := newTransportSession(stream, &signalWriteCloser{signal: writes})
		var failure error = makeConnectionLostError(tls.RecordHeaderError{Msg: "oversized record"}, "append session")
		if requests > 1 {
			failure = &ServerError{Status: 412, Message: "412"}
		}
		go func() {
			<-writes
			time.Sleep(5 * time.Millisecond)
			transport.reportError(failure)
		}()
		return transport, nil
	}
	session, _ := stream.AppendSession(ctx, nil)
	future, _ := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	ticket, _ := future.Wait(ctx)
	_, err := ticket.Ack(ctx)
	session.Close()
	var indefinite *IndefiniteAppendError
	if !errors.As(err, &indefinite) {
		t.Fatalf("expected IndefiniteAppendError, got %T: %v (hasNoSideEffects=%v)", err, err, hasNoSideEffects(err))
	}
}

// spec: r1 T9, E3
func TestAppendSession_WriteToEndedRequestFailsWithConnectionLost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(1)})
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{})
		transport.Close() // response ended cleanly before the first write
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
	_, err = ticket.Ack(ctx)
	closeErr := session.Close()
	// A request that ended before its batch was acked was lost (spec T9).
	// No batch was in flight, so the error is definite (spec E3).
	var lost *ConnectionLostError
	if !errors.As(err, &lost) || !errors.As(closeErr, &lost) || !hasNoSideEffects(err) || !hasNoSideEffects(closeErr) {
		t.Fatalf("expected a definite ConnectionLostError, got ack %T %v and close %T %v", err, err, closeErr, closeErr)
	}
}
