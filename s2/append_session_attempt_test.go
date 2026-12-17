package s2

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// newRequestPerAttemptSession returns a session that opens a new fake
// request for each attempt, and a function that returns the request the next
// batch is written to, once it is written.
func newRequestPerAttemptSession(t *testing.T, ctx context.Context) (*AppendSession, func() *transportAppendSession) {
	t.Helper()
	retryCfg := &RetryConfig{MaxAttempts: new(1)}
	stream := newTestStreamClientForAppend(retryCfg)
	transports := make(chan *transportAppendSession, 4)
	written := make(chan struct{}, 4)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: written})
		transports <- transport
		return transport, nil
	}
	var current *transportAppendSession
	nextWrite := func() *transportAppendSession {
		t.Helper()
		select {
		case <-written:
		case <-ctx.Done():
			t.Fatal("batch was not written")
		}
		select {
		case current = <-transports:
		default:
		}
		return current
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, nextWrite
}

func ackSeq(seq uint64) *AppendAck {
	return &AppendAck{
		Start: StreamPosition{SeqNum: seq},
		End:   StreamPosition{SeqNum: seq + 1},
		Tail:  StreamPosition{SeqNum: seq + 1},
	}
}

// spec: r1 A7
func TestAppendSessionFlush(t *testing.T) {
	record := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}

	t.Run("nothing accepted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		session, _ := newRequestPerAttemptSession(t, ctx)
		if err := session.Flush(ctx); err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	})

	t.Run("waits for every earlier batch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		session, nextWrite := newRequestPerAttemptSession(t, ctx)
		for range 2 {
			if _, err := session.Submit(ctx, record); err != nil {
				t.Fatal(err)
			}
		}
		transport := nextWrite()
		nextWrite()
		flushed := make(chan error, 1)
		go func() { flushed <- session.Flush(ctx) }()
		transport.acksCh <- ackSeq(0)
		select {
		case err := <-flushed:
			t.Fatalf("Flush returned with the second batch unacked: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		transport.acksCh <- ackSeq(1)
		if err := <-flushed; err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	})

	t.Run("leaves the outcome to the ticket", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		session, nextWrite := newRequestPerAttemptSession(t, ctx)
		future, err := session.submitAsync(record)
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		nextWrite().acksCh <- ackSeq(0)
		if err := session.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		// The Producer reads the ticket's channel directly.
		if result, ok := <-ticket.ackCh; !ok || result.ack == nil {
			t.Fatal("Flush took the batch's outcome from its ticket")
		}
	})

	t.Run("canceled wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		session, _ := newRequestPerAttemptSession(t, ctx)
		if _, err := session.Submit(ctx, record); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancelWait := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancelWait()
		if err := session.Flush(waitCtx); !isAborted(err, context.DeadlineExceeded) {
			t.Fatalf("expected an AbortedError, got %v", err)
		}
		if session.State().Status != AppendSessionStatusOpen {
			t.Fatal("canceling Flush closed the session")
		}
	})

	t.Run("fails with the session's failure", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(10 * time.Second), MaxBaseDelay: new(10 * time.Second)})
		// The request fails to open, so the batch is never sent.
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			return nil, &ServerError{Status: 503, Code: "unavailable", Message: "try later"}
		}
		sessionCtx, abort := context.WithCancel(ctx)
		session, err := stream.AppendSession(sessionCtx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		if _, err := session.Submit(ctx, record); err != nil {
			t.Fatal(err)
		}
		for {
			session.stateMu.RLock()
			backingOff := !session.retryAt.IsZero()
			session.stateMu.RUnlock()
			if backingOff {
				break
			}
			if ctx.Err() != nil {
				t.Fatal("session did not back off")
			}
			time.Sleep(time.Millisecond)
		}
		abort()
		// The unsent batch fails with SessionClosedError, but Flush returns
		// the session's failure, the abort.
		err = session.Flush(ctx)
		if !isAborted(err, context.Canceled) || errors.As(err, new(*SessionClosedError)) {
			t.Fatalf("expected the abort, got %v", err)
		}
	})
}

// An error on a request with nothing in flight ends the attempt quietly,
// unless it is a protocol violation, which fails the session.
//
// spec: r1 T9 A8
func TestAppendSessionIdleAttemptEnding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		fails bool
	}{
		{"non-retryable server error", &ServerError{Status: 400, Code: "invalid", Message: "rejected"}, false},
		{"protocol error", makeProtocolError(errors.New("bad frame"), "test"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			session, nextWrite := newRequestPerAttemptSession(t, ctx)
			record := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}

			first, err := session.Submit(ctx, record)
			if err != nil {
				t.Fatal(err)
			}
			transport := nextWrite()
			transport.acksCh <- ackSeq(0)
			if _, err := first.Ack(ctx); err != nil {
				t.Fatal(err)
			}
			transport.errorsCh <- tc.err

			if tc.fails {
				for session.State().Status == AppendSessionStatusOpen {
					if ctx.Err() != nil {
						t.Fatal("session did not fail")
					}
					time.Sleep(time.Millisecond)
				}
				if err := session.Close(); !errors.As(err, new(*ProtocolError)) {
					t.Fatalf("expected Close to fail with the ProtocolError, got %v", err)
				}
				return
			}

			// The attempt ends, and the next batch opens a new request.
			select {
			case <-transport.closed:
			case <-ctx.Done():
				t.Fatal("the attempt did not end")
			}
			second, err := session.Submit(ctx, record)
			if err != nil {
				t.Fatal(err)
			}
			if next := nextWrite(); next == transport {
				t.Fatal("the next batch did not open a new request")
			} else {
				transport = next
			}
			transport.acksCh <- ackSeq(1)
			if _, err := second.Ack(ctx); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatalf("expected a clean close, got %v", err)
			}
		})
	}
}

// spec: r1 A8c
func TestAppendSession_AbortWithNothingPendingClosesCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream := newTestStreamClientForAppend(defaultRetryConfig)
	sessionCtx, abort := context.WithCancel(ctx)
	session, err := stream.AppendSession(sessionCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	abort()
	for session.State().Status == AppendSessionStatusOpen {
		if ctx.Err() != nil {
			t.Fatal("the abort did not close the session")
		}
		time.Sleep(time.Millisecond)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("expected a clean close, got %v", err)
	}
}

// spec: r1 A8a
func TestAppendSession_ErrorAfterCloseWithNothingPendingClosesCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	session, _ := newRequestPerAttemptSession(t, ctx)
	// Close was called, and a protocol error arrives before it finishes.
	session.closing.Store(true)
	session.failAllInflight(makeProtocolError(errors.New("bad frame"), "test"))
	if err := session.Close(); err != nil {
		t.Fatalf("expected a clean close, got %v", err)
	}
}

// A batch behind the oldest one fails with SessionClosedError, whose message
// gives the attempt count once, in the session's failure.
//
// spec: r1 A6a, E7
func TestAppendSession_SessionClosedOutcomeCountsAttemptsOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	retryCfg := &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(50 * time.Millisecond), MaxBaseDelay: new(50 * time.Millisecond)}
	stream := newTestStreamClientForAppend(retryCfg)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return nil, &ServerError{Status: 503, Code: "unavailable", Message: "try later"}
	}
	session, err := withRetry(t, stream, retryCfg).AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	record := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	if _, err := session.Submit(ctx, record); err != nil {
		t.Fatal(err)
	}
	second, err := session.Submit(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	_, err = second.Ack(ctx)
	if !errors.As(err, new(*SessionClosedError)) || strings.Count(err.Error(), "after 2 attempts") != 1 {
		t.Fatalf("expected a SessionClosedError that gives the attempt count once, got %v", err)
	}
}
