package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// ackingWriter acks each one-record batch as it is written.
type ackingWriter struct {
	transport atomic.Pointer[transportAppendSession]
}

func (w *ackingWriter) Write(p []byte) (int, error) {
	w.transport.Load().acksCh <- &AppendAck{End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
	return len(p), nil
}

func (w *ackingWriter) Close() error { return nil }

// A batch that Submit accepts while Close runs is still appended: Close
// waits for it instead of failing it.
//
// spec: r1 A8a
func TestAppendSessionBatchAcceptedDuringCloseIsAppended(t *testing.T) {
	var spin atomic.Int64
	for i := range 30000 {
		stream := newTestStreamClientForAppend(defaultRetryConfig)
		writer := &ackingWriter{}
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, writer)
			writer.transport.Store(transport)
			return transport, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var ticket *Ticket
		var submitErr, closeErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ticket, submitErr = session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		}()
		go func() {
			defer wg.Done()
			<-start
			// Vary when Close lands relative to Submit.
			for range i % 3000 {
				spin.Add(1)
			}
			closeErr = session.Close()
		}()
		close(start)
		wg.Wait()
		if submitErr == nil {
			if _, err := ticket.Ack(ctx); err != nil {
				t.Fatalf("run %d: accepted batch failed with %v; Close returned %v", i, err, closeErr)
			}
		}
		cancel()
	}
}

// Sessions that wait on the same dial each fail with ConnectError once the
// connection timeout passes, not one after another.
//
// spec: r1 T7a
func TestAppendSessionsWaitingOnOneDialFailTogether(t *testing.T) {
	// The server accepts connections and never answers the TLS handshake.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var mu sync.Mutex
	var held []net.Conn
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	}()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	const connectionTimeout = 200 * time.Millisecond
	url := "https://" + listener.Addr().String()
	client := newTestClient(t, &ClientOptions{
		Endpoints:         &Endpoints{Account: url, Basin: url},
		ConnectionTimeout: connectionTimeout,
		RequestTimeout:    50 * time.Millisecond,
		RetryConfig:       &RetryConfig{MaxAttempts: 1},
	})
	defer client.Close()

	const sessions = 4
	errs := make([]error, sessions)
	took := make([]time.Duration, sessions)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = appendOneBatch(t, client.Basin("my-basin").Stream(StreamName(fmt.Sprintf("s%d", i))))
			took[i] = time.Since(start)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		var connectErr *ConnectError
		if !errors.As(err, &connectErr) {
			t.Fatalf("session %d: got %T (%v), want ConnectError", i, err, err)
		}
		// Failing one after another would take a multiple of the timeout.
		if took[i] >= 2*connectionTimeout {
			t.Fatalf("session %d failed after %v, want about %v", i, took[i], connectionTimeout)
		}
	}
}

// An ack that a timed-out request delivers late is ignored: the batch was
// already resent, and its ack comes from the new request.
//
// spec: r1 T10
func TestAppendSessionIgnoresLateAckFromEndedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retryConfig := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
		stream := newTestStreamClientForAppend(retryConfig)
		stream.basinClient.requestTimeout = 400 * time.Millisecond
		var transports []*transportAppendSession
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, &signalWriteCloser{})
			transports = append(transports, transport)
			return transport, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		// The first request times out and the batch is resent on a second.
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if len(transports) != 2 {
			t.Fatalf("opened %d requests, want 2", len(transports))
		}
		ack := &AppendAck{End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
		transports[0].acksCh <- ack
		synctest.Wait()
		transports[1].acksCh <- ack
		if _, err := ticket.Ack(ctx); err != nil {
			t.Fatalf("batch failed: %v", err)
		}
		synctest.Wait()
		if err := session.Close(); err != nil {
			t.Fatalf("the late ack failed the session: %v", err)
		}
	})
}

// An ack received before the ack timeout settles its batch, whichever of the
// two the session handles first.
//
// spec: r1 T10
func TestAppendSessionAckReceivedBeforeAckTimeoutSettlesItsBatch(t *testing.T) {
	for range 50 {
		session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{MaxAttempts: 1}, 1)
		session.inflightMu.Lock()
		entries[0].requestTimeout = time.Millisecond
		entries[0].attemptStart = time.Now().Add(-time.Hour)
		session.inflightMu.Unlock()
		// The ack is received, and then the timer expires.
		transport.acksCh <- &AppendAck{End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
		session.checkTimeouts()
		go session.readAcks(transport)

		select {
		case result := <-entries[0].resultCh:
			if result.err != nil {
				t.Fatalf("acked batch failed: %v", result.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("acked batch did not settle")
		}
	}
}

// A request closed before its response began releases whoever waits on its
// acks.
//
// spec: r1 T10
func TestAppendRequestClosedBeforeResponseEndsItsChannels(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	transport, err := newFrameServedStreamClient(rt).createAppendSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = transport.Close()
	select {
	case _, open := <-transport.errorsCh:
		if open {
			t.Fatal("expected no error from a request the session closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the closed request left its channels open")
	}
}

// Every batch sent before the response began is timed for its ack from then
// on, not only the oldest.
//
// spec: r1 T7c
func TestAppendSessionTimesEveryBatchSentBeforeResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestTimeout = 5 * time.Second
		server := &scriptedAppendServer{t: t, delay: time.Second}
		stream := newScriptedStreamClient(server)
		stream.basinClient.requestTimeout = requestTimeout
		retryConfig := &RetryConfig{MaxAttempts: 1}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		defer cancel()
		var tickets []*Ticket
		for range 2 {
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			tickets = append(tickets, ticket)
		}
		// Both batches are sent, then the response begins.
		time.Sleep(2 * time.Second)
		server.ack(0, false)
		if _, err := tickets[0].Ack(ctx); err != nil {
			t.Fatalf("first batch: %v", err)
		}
		acked := time.Now()
		_, err = tickets[1].Ack(ctx)
		var timeoutErr *TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("unacked batch failed with %T (%v), want TimeoutError", err, err)
		}
		if elapsed := time.Since(acked); elapsed != requestTimeout {
			t.Fatalf("unacked batch timed out after %v, want %v", elapsed, requestTimeout)
		}
	})
}

// A response that begins just after the request timeout fired fails with
// TimeoutError: the timer already canceled the request.
//
// spec: r1 T7b
func TestAppendSessionResponseAfterRequestTimeoutIsATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestTimeout = time.Second
		ack, err := proto.Marshal(&pb.AppendAck{
			Start: &pb.StreamPosition{SeqNum: 0},
			End:   &pb.StreamPosition{SeqNum: 1},
			Tail:  &pb.StreamPosition{SeqNum: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		// The server answers 200 and acks the batch, a moment too late.
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			go func() {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}()
			time.Sleep(requestTimeout + time.Millisecond)
			body := io.NopCloser(bytes.NewReader(framing.CreateFrame(ack, false, framing.CompressionNone)))
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
		})
		stream := newFrameServedStreamClient(rt)
		stream.basinClient.requestTimeout = requestTimeout
		retryConfig := &RetryConfig{MaxAttempts: 1}
		ctx, cancel := context.WithCancel(context.Background())
		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		defer cancel()
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ticket.Ack(ctx)
		var timeoutErr *TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("got %T (%v), want TimeoutError", err, err)
		}
	})
}

// Once Flush returns, the covered batch's ticket has already settled and
// returns its ack even if awaited with an already-canceled context.
//
// spec: r1 A7
func TestAppendSessionFlushSettlesTicketBeforeReturning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	for range 200 {
		stream := newTestStreamClientForAppend(defaultRetryConfig)
		writer := &ackingWriter{}
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, writer)
			writer.transport.Store(transport)
			return transport, nil
		}
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Flush(ctx); err != nil {
			t.Fatalf("Flush failed: %v", err)
		}
		ack, err := ticket.Ack(canceledCtx)
		if err != nil {
			t.Fatalf("ticket.Ack after Flush returned %v, want settled ack", err)
		}
		if ack == nil || ack.End.SeqNum != 1 {
			t.Fatalf("unexpected ack: %+v", ack)
		}
		_ = session.Close()
	}
}

// A waiting Submit rejected when the session fails terminally observes
// IsOpen() == false and zero unacked counts immediately on return.
//
// spec: r1 A9
func TestAppendSessionRejectedSubmitSeesClosedState(t *testing.T) {
	batch := &AppendInput{Records: []AppendRecord{{Body: make([]byte, MaxBatchMeteredBytes-MinRecordMeteredBytes)}}}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 1})
		written := make(chan struct{}, 1)
		failCh := make(chan error, 1)
		defer close(failCh)
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, &notifyWriteCloser{onWrite: func() {
				select {
				case written <- struct{}{}:
				default:
				}
			}})
			go func() {
				if err := <-failCh; err != nil {
					transport.errorsCh <- err
				}
			}()
			return transport, nil
		}
		session, err := stream.AppendSession(ctx, &AppendSessionOptions{
			MaxUnackedBytes: MaxBatchMeteredBytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		if _, err := session.Submit(ctx, batch); err != nil {
			t.Fatal(err)
		}
		<-written

		submitDone := make(chan error, 1)
		go func() {
			_, err := session.Submit(ctx, batch)
			if err != nil {
				if session.IsOpen() {
					submitDone <- errors.New("IsOpen() was true after waiting Submit was rejected")
					return
				}
				if got := session.UnackedBytes(); got != 0 {
					submitDone <- fmt.Errorf("UnackedBytes() = %d, want 0", got)
					return
				}
				if got := session.UnackedBatches(); got != 0 {
					submitDone <- fmt.Errorf("UnackedBatches() = %d, want 0", got)
					return
				}
			}
			submitDone <- err
		}()
		// Wait until the second Submit is durably blocked in capacity.reserve.
		synctest.Wait()
		failCh <- &FencingTokenMismatchError{ServerError: &ServerError{Status: http.StatusPreconditionFailed, Code: "fencing_token_mismatch"}}

		err = <-submitDone
		var closedErr *SessionClosedError
		if !errors.As(err, &closedErr) {
			t.Fatalf("waiting Submit returned %v, want SessionClosedError", err)
		}
		var mismatch *FencingTokenMismatchError
		if !errors.As(closedErr.Failure(), &mismatch) {
			t.Fatalf("SessionClosedError.Failure() = %v, want FencingTokenMismatchError", closedErr.Failure())
		}
	})
}

type notifyWriteCloser struct {
	onWrite func()
}

func (n *notifyWriteCloser) Write(p []byte) (int, error) {
	if n.onWrite != nil {
		n.onWrite()
	}
	return len(p), nil
}

func (n *notifyWriteCloser) Close() error { return nil }

// Once an idle request is closed, a late ack buffered on that request is
// ignored rather than failing the session with ProtocolError.
//
// spec: r1 T10
func TestAppendSessionIgnoresLateAckAfterIdleClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := newTestStreamClientForAppend(defaultRetryConfig)
		var transports []*transportAppendSession
		var mu sync.Mutex
		var nextSeq uint64
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			var transport *transportAppendSession
			transport = newTransportSession(stream, &notifyWriteCloser{onWrite: func() {
				mu.Lock()
				seq := nextSeq
				nextSeq++
				mu.Unlock()
				transport.acksCh <- &AppendAck{
					Start: StreamPosition{SeqNum: seq},
					End:   StreamPosition{SeqNum: seq + 1},
					Tail:  StreamPosition{SeqNum: seq + 1},
				}
			}})
			mu.Lock()
			transports = append(transports, transport)
			mu.Unlock()
			return transport, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		t1, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Ack(ctx); err != nil {
			t.Fatal(err)
		}

		// Wait past the idle timeout so closeIdleRequest takes the request out of use.
		time.Sleep(appendIdleTimeout + time.Second)
		synctest.Wait()

		// A late ack arriving on the closed idle request must be ignored.
		mu.Lock()
		first := transports[0]
		mu.Unlock()
		first.acksCh <- &AppendAck{
			Start: StreamPosition{SeqNum: 1},
			End:   StreamPosition{SeqNum: 2},
			Tail:  StreamPosition{SeqNum: 2},
		}
		synctest.Wait()

		if !session.IsOpen() {
			t.Fatalf("session closed after late ack on idle request: %v", session.Close())
		}
		t2, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("b")}}})
		if err != nil {
			t.Fatalf("Submit after idle close failed: %v", err)
		}
		ack2, err := t2.Ack(ctx)
		if err != nil || ack2.End.SeqNum != 2 {
			t.Fatalf("second batch got %+v, %v; want seq_num 2", ack2, err)
		}
	})
}
