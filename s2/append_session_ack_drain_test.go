package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

func TestAppendSession_ReadAcksDrainsBeforeError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		policy      AppendRetryPolicy
		status      int
		code        string
		maxAttempts int
		unacked     int
		wantRetry   bool
	}{
		{"retry unacknowledged only", AppendRetryPolicyAll, 503, "unavailable", 3, 1, true},
		{"all acknowledged", AppendRetryPolicyAll, 503, "unavailable", 3, 0, true},
		{"no side effects", AppendRetryPolicyNoSideEffects, 503, "unavailable", 3, 1, false},
		{"no side effects all acknowledged", AppendRetryPolicyNoSideEffects, 503, "unavailable", 3, 0, true},
		{"no side effects safe error", AppendRetryPolicyNoSideEffects, 429, "rate_limited", 3, 1, true},
		{"nonretryable error", AppendRetryPolicyAll, 400, "validation", 3, 1, false},
		{"retry exhausted", AppendRetryPolicyAll, 503, "unavailable", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ackCount = appendAckChannelBuffer
			session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
				AppendRetryPolicy: tc.policy,
				MaxAttempts:       new(tc.maxAttempts),
			}, ackCount+tc.unacked)

			// Decode an actual response before consuming it, as when the
			// transport reader runs ahead of the session's ACK goroutine.
			var body bytes.Buffer
			for i := range ackCount {
				data, err := proto.Marshal(&pb.AppendAck{
					Start: &pb.StreamPosition{SeqNum: uint64(i)},
					End:   &pb.StreamPosition{SeqNum: uint64(i + 1)},
					Tail:  &pb.StreamPosition{SeqNum: uint64(ackCount)},
				})
				if err != nil {
					t.Fatal(err)
				}
				body.Write(framing.CreateFrame(data, false, framing.CompressionNone))
			}
			body.Write(framing.CreateFrameWithStatus(
				[]byte(fmt.Sprintf(`{"code":%q,"message":"response failed"}`, tc.code)),
				true, framing.CompressionNone, tc.status,
			))
			transport.readAcksLoop(&http.Response{Body: io.NopCloser(&body)})
			if len(transport.acksCh) != ackCount || len(transport.errorsCh) != 1 {
				t.Fatal("response did not buffer all ACKs followed by the terminal error")
			}

			session.readAcks(transport)

			if tc.wantRetry {
				// Exercise the next send, including the non-idempotent input
				// path. Already acknowledged records must never be replayed.
				writes := make(chan struct{}, len(entries))
				retryTransport := newTransportSession(session.streamClient, &signalWriteCloser{signal: writes})
				t.Cleanup(func() { retryTransport.Close() })
				if session.currentSession != nil {
					t.Fatal("terminal error did not clear the failed session")
				}
				session.currentSession = retryTransport
				session.submitInflightBatches()
				if got := len(writes); got != tc.unacked {
					t.Fatalf("retry wrote %d batches, want only %d unacknowledged batches", got, tc.unacked)
				}
			}

			for i, entry := range entries[:ackCount] {
				select {
				case result := <-entry.resultCh:
					if result == nil || result.err != nil || result.ack == nil {
						t.Fatalf("acknowledged batch %d did not succeed: %+v", i, result)
					}
					if result.ack.Start.SeqNum != uint64(i) || result.ack.End.SeqNum != uint64(i+1) {
						t.Fatalf("batch %d got wrong ACK: %+v", i, result.ack)
					}
				default:
					t.Fatalf("acknowledged batch %d was left pending", i)
				}
			}
			if got := session.State().LastAck; got == nil || got.End.SeqNum != ackCount {
				t.Fatalf("last acknowledged position = %+v, want end %d", got, ackCount)
			}
			if got := transport.pendingWrites; got != tc.unacked {
				t.Fatalf("pending writes = %d, want %d", got, tc.unacked)
			}

			remaining := 0
			if tc.wantRetry {
				remaining = tc.unacked
				if session.closed {
					t.Fatal("retryable session was closed")
				}
			} else {
				select {
				case result := <-entries[ackCount].resultCh:
					if result == nil || result.err == nil {
						t.Fatalf("unacknowledged batch did not fail: %+v", result)
					}
					if !errors.Is(result.err, transport.terminalError()) {
						t.Fatalf("expected terminal error %v, got %v", transport.terminalError(), result.err)
					}
				default:
					t.Fatal("unacknowledged batch was left pending after terminal failure")
				}
			}
			if len(session.inflightQueue) != remaining || session.capacity.curBytes != int64(remaining) {
				t.Fatalf("queue/capacity not released: queue=%d bytes=%d, want %d",
					len(session.inflightQueue), session.capacity.curBytes, remaining)
			}
		})
	}
}

// spec: r1 A6a, E5
func TestAppendSession_PreservesUncertaintyForUnresolvedBatches(t *testing.T) {
	session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
		AppendRetryPolicy: AppendRetryPolicyAll,
		MaxAttempts:       new(3),
	}, 2)

	// A late batch enqueued after the failure was never sent on the failed session.
	session.capacity = newCapacityTracker(1024)
	session.capacity.curBytes = 2
	if err := session.capacity.reserve(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	unsent, err := session.enqueueReservedEntry(&AppendInput{Records: []AppendRecord{{Body: []byte("late")}}}, 1)
	if err != nil {
		t.Fatal(err)
	}

	session.handleSessionError(transport, serverError(503, "unavailable"))
	if session.closed {
		t.Fatal("retryable error closed the session")
	}
	for i, entry := range entries {
		if !entry.priorUncertainty {
			t.Fatalf("sent batch %d not marked uncertain", i)
		}
	}
	if unsent.priorUncertainty {
		t.Fatal("unsent batch marked uncertain")
	}

	final := serverError(403, "permission_denied")
	session.failAllInflight(final)

	for i, entry := range entries {
		result := <-entry.resultCh
		var indefinite *IndefiniteAppendError
		if result == nil || !errors.As(result.err, &indefinite) || indefinite.FinalAttemptError() != final {
			t.Fatalf("batch %d: expected indefinite failure wrapping final error, got %+v", i, result)
		}
		if hasNoSideEffects(result.err) {
			t.Fatalf("batch %d reported as side-effect free", i)
		}
	}
	// The unsent batch was not appended, so it fails with SessionClosedError
	// carrying the session's failure (spec A6a).
	result := <-unsent.resultCh
	var closed *SessionClosedError
	var indefinite *IndefiniteAppendError
	if result == nil || !errors.As(result.err, &closed) || !errors.As(closed.Failure(), &indefinite) || indefinite.FinalAttemptError() != final {
		t.Fatalf("unsent batch: expected SessionClosedError carrying the wrapped final error, got %+v", result)
	}
}

func TestAppendSession_ReadAcksHandlesErrorAfterAckChannelCloses(t *testing.T) {
	// Exercise both select choices when the ACK channel is already empty
	// and closed but a terminal error is still buffered.
	for range 32 {
		session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
			AppendRetryPolicy: AppendRetryPolicyAll,
			MaxAttempts:       new(3),
		}, 1)
		terminalErr := &ServerError{Status: 400, Message: "bad request"}
		transport.reportError(terminalErr)
		close(transport.errorsCh)
		close(transport.acksCh)

		session.readAcks(transport)

		select {
		case result := <-entries[0].resultCh:
			if result == nil || !errors.Is(result.err, terminalErr) {
				t.Fatalf("expected terminal error %v, got %+v", terminalErr, result)
			}
		default:
			t.Fatal("closed ACK channel hid the buffered terminal error")
		}
	}
}

func TestAppendSession_ReadAcksErrorDoesNotWaitForChannelClose(t *testing.T) {
	session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
		AppendRetryPolicy: AppendRetryPolicyAll,
		MaxAttempts:       new(3),
	}, 1)
	terminalErr := &ServerError{Status: 400, Message: "connection rejected"}
	transport.reportError(terminalErr)
	// connectAndRead can report an error without ever starting readAcksLoop,
	// so neither channel is closed in this case.
	done := make(chan struct{})
	go func() {
		session.readAcks(transport)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		close(transport.acksCh)
		<-done
		t.Fatal("error handling waited for the ACK channel to close")
	}
	select {
	case result := <-entries[0].resultCh:
		if result == nil || !errors.Is(result.err, terminalErr) {
			t.Fatalf("expected terminal error %v, got %+v", terminalErr, result)
		}
	default:
		t.Fatal("unacknowledged batch did not fail")
	}
}

func newAppendAckDrainSession(t *testing.T, retryCfg *RetryConfig, count int) (*AppendSession, *transportAppendSession, []*inflightEntry) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream := newTestStreamClientForAppend(retryCfg)
	transport := newTransportSession(stream, &signalWriteCloser{})
	transport.acksCh = make(chan *AppendAck, appendAckChannelBuffer)
	t.Cleanup(func() { transport.Close() })
	session := &AppendSession{
		streamClient:   stream,
		options:        &AppendSessionOptions{},
		capacity:       newCapacityTracker(1024),
		sessionRefs:    make(map[*transportAppendSession]int),
		currentSession: transport,
		pumpCtx:        ctx,
		pumpCancel:     cancel,
		closeDone:      make(chan struct{}),
		wakeup:         make(chan struct{}, 1),
	}
	// These tests drive the session by hand, so it runs no pump.
	session.pumpOnce.Do(func() {})
	entries := make([]*inflightEntry, count)
	for i := range count {
		if err := session.capacity.reserve(ctx, 1); err != nil {
			t.Fatal(err)
		}
		entry, err := session.enqueueReservedEntry(&AppendInput{
			Records: []AppendRecord{{Body: []byte(fmt.Sprintf("record-%d", i))}},
		}, 1)
		if err != nil {
			t.Fatal(err)
		}
		entries[i] = entry
	}
	// Drive sends and ACK consumption separately so the response can be
	// fully buffered without relying on goroutine scheduling or sleeps.
	session.submitInflightBatches()
	return session, transport, entries
}

// spec: r1 A6a, E5
func TestAppendSession_MaxAttemptsKeepsFinalErrorReachable(t *testing.T) {
	for _, tc := range []struct {
		name           string
		errs           []error
		wantIndefinite bool
	}{
		{
			name: "all_attempts_side_effect_free",
			errs: []error{serverError(429, "rate_limited"), serverError(429, "rate_limited")},
		},
		{
			name:           "earlier_attempt_uncertain",
			errs:           []error{serverError(503, "unavailable"), serverError(429, "rate_limited")},
			wantIndefinite: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{
				AppendRetryPolicy: AppendRetryPolicyAll,
				MaxAttempts:       new(len(tc.errs)),
			}, 2)
			for _, err := range tc.errs {
				session.sessionMu.Lock()
				session.currentSession = transport
				session.sessionMu.Unlock()
				session.handleSessionError(transport, err)
			}

			final := tc.errs[len(tc.errs)-1]
			for i, entry := range entries {
				result := <-entry.resultCh
				if result == nil {
					t.Fatalf("batch %d: no result", i)
				}
				var indefinite *IndefiniteAppendError
				if errors.As(result.err, &indefinite) != tc.wantIndefinite {
					t.Fatalf("batch %d: indefinite = %v, want %v (%v)", i, !tc.wantIndefinite, tc.wantIndefinite, result.err)
				}
				inner := result.err
				if indefinite != nil {
					inner = indefinite.FinalAttemptError()
				}
				// After a definite error, only the oldest batch gets the
				// error. Later batches fail with SessionClosedError (spec A6a).
				var closed *SessionClosedError
				if !tc.wantIndefinite && i > 0 {
					if !errors.As(result.err, &closed) {
						t.Fatalf("batch %d: expected SessionClosedError, got %v", i, result.err)
					}
					inner = closed.Failure()
				}
				var s2Err *ServerError
				if !errors.As(inner, &s2Err) || s2Err != final {
					t.Fatalf("batch %d: final ServerError not reachable from %v", i, inner)
				}
				if hasNoSideEffects(result.err) == tc.wantIndefinite {
					t.Fatalf("batch %d: HasNoSideEffects = %v, want %v", i, tc.wantIndefinite, !tc.wantIndefinite)
				}
			}
		})
	}
}

// The final ack of a closing session closes it before the batch's ticket
// settles. Close isn't called here, so nothing else can close the session.
//
// spec: r1 A8a, A9
func TestFinalAckClosesClosingSession(t *testing.T) {
	session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{MaxAttempts: new(1)}, 1)
	session.closing.Store(true)
	done := make(chan struct{})
	go func() {
		session.readAcks(transport)
		close(done)
	}()
	defer func() {
		close(transport.errorsCh)
		close(transport.acksCh)
		<-done
	}()
	ack := AppendAck{Start: StreamPosition{SeqNum: 0}, End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
	transport.acksCh <- &ack
	select {
	case <-entries[0].settled:
	case <-time.After(time.Second):
		t.Fatal("the batch never settled")
	}
	if got := session.State(); got.Status != AppendSessionStatusClosed || got.UnackedBatches != 0 || got.AckedBatches != 1 || got.LastAck == nil || *got.LastAck != ack {
		t.Fatalf("got %+v, want closed with the ack", got)
	}
}
