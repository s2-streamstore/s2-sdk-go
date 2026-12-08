package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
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

// When a 200 OK append response is being read and writing the next batch fails
// after all earlier batches were acked, readAcks waits for readAcksLoop to
// decode a buffered malformed frame and fails the session with ProtocolError
// instead of closing the response early and retrying.
//
// spec: r1 A3, T9
func TestAppendSessionReadAcksDeliversProtocolErrorWhenSendFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ackBytes, err := proto.Marshal(&pb.AppendAck{
			Start: &pb.StreamPosition{SeqNum: 0},
			End:   &pb.StreamPosition{SeqNum: 1},
			Tail:  &pb.StreamPosition{SeqNum: 1},
		})
		if err != nil {
			t.Fatal(err)
		}

		var attempts atomic.Int32
		respPR, respPW := io.Pipe()
		releaseMalformed := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseMalformed) }) }
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) > 1 {
				_ = req.Body.Close()
				return nil, errors.New("unexpected retry after protocol error")
			}
			go func() {
				// Read Batch 1 frame from req.Body, ack it, then close req.Body
				// so Batch 2's write fails before resp.Body delivers a malformed
				// frame.
				fr := framing.NewFrameReader(req.Body)
				if _, err := fr.ReadFrame(); err != nil {
					_ = respPW.Close()
					return
				}
				_, _ = respPW.Write(framing.CreateFrame(ackBytes, false, framing.CompressionNone))
				_ = req.Body.Close()

				<-releaseMalformed
				// Invalid frame flags (reserved compression bits = 3) -> ErrMalformedFrame.
				_, _ = respPW.Write([]byte{0, 0, 1, 0x60})
				_ = respPW.Close()
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       respPR,
				Request:    req,
			}, nil
		})
		defer respPW.Close()

		stream := newFrameServedStreamClient(rt)
		stream.basinClient.requestTimeout = 5 * time.Second
		retryConfig := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		defer release()

		t1, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Ack(ctx); err != nil {
			t.Fatalf("first batch failed: %v", err)
		}

		t2, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("b")}}})
		if err != nil {
			t.Fatal(err)
		}
		// Let Batch 2 hit the closed req.Body and deliver sendFailedCh to readAcks.
		synctest.Wait()
		release()

		_, err = t2.Ack(ctx)
		var closedErr *SessionClosedError
		if !errors.As(err, &closedErr) {
			t.Fatalf("unsent second batch got %T (%v), want SessionClosedError wrapping ProtocolError", err, err)
		}
		var protoErr *ProtocolError
		if !errors.As(closedErr.Failure(), &protoErr) {
			t.Fatalf("SessionClosedError.Failure() = %T (%v), want ProtocolError", closedErr.Failure(), closedErr.Failure())
		}
		if closeErr := session.Close(); !errors.As(closeErr, &protoErr) {
			t.Fatalf("session.Close() = %T (%v), want ProtocolError", closeErr, closeErr)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})
}

// When sendStopped is already set on a live 200 OK response and a new batch is
// submitted while the response hangs open, ensureHeadAckTimer starts the T7c
// ack timer so the session fails with TimeoutError instead of hanging forever.
//
// spec: r1 T7c, T9
func TestAppendSessionHungResponseAfterSendStoppedTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ackBytes, err := proto.Marshal(&pb.AppendAck{
			Start: &pb.StreamPosition{SeqNum: 0},
			End:   &pb.StreamPosition{SeqNum: 1},
			Tail:  &pb.StreamPosition{SeqNum: 1},
		})
		if err != nil {
			t.Fatal(err)
		}

		const requestTimeout = 2 * time.Second
		respPR, respPW := io.Pipe()
		defer respPW.Close()
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			go func() {
				fr := framing.NewFrameReader(req.Body)
				if _, err := fr.ReadFrame(); err != nil {
					_ = respPW.Close()
					return
				}
				_, _ = respPW.Write(framing.CreateFrame(ackBytes, false, framing.CompressionNone))
				_ = req.Body.Close()
				// Intentionally leave respPW open until the test or request
				// context cancels.
				<-req.Context().Done()
				_ = respPW.Close()
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       respPR,
				Request:    req,
			}, nil
		})

		stream := newFrameServedStreamClient(rt)
		stream.basinClient.requestTimeout = requestTimeout
		retryConfig := &RetryConfig{MaxAttempts: 1}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		t1, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Ack(ctx); err != nil {
			t.Fatalf("first batch failed: %v", err)
		}

		// Stop sending while the session is idle on the open 200 response, then
		// submit a fresh untimed batch; ensureHeadAckTimer must arm T7c.
		session.sessionMu.RLock()
		cur := session.currentSession
		session.sessionMu.RUnlock()
		cur.failSend(io.ErrClosedPipe)
		synctest.Wait()

		start := time.Now()
		t2, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("b")}}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = t2.Ack(ctx)
		var closedErr *SessionClosedError
		if !errors.As(err, &closedErr) {
			t.Fatalf("unsent second batch got %T (%v), want SessionClosedError wrapping TimeoutError", err, err)
		}
		var timeoutErr *TimeoutError
		if !errors.As(closedErr.Failure(), &timeoutErr) {
			t.Fatalf("SessionClosedError.Failure() = %T (%v), want TimeoutError", closedErr.Failure(), closedErr.Failure())
		}
		if elapsed := time.Since(start); elapsed != requestTimeout {
			t.Fatalf("timed out after %v, want %v", elapsed, requestTimeout)
		}
	})
}

type hookWriteCloser struct {
	onWrite func()
	onClose func()
}

func (h *hookWriteCloser) Write(p []byte) (int, error) {
	if h.onWrite != nil {
		h.onWrite()
	}
	return len(p), nil
}

func (h *hookWriteCloser) Close() error {
	if h.onClose != nil {
		h.onClose()
	}
	return nil
}

// Claiming a failed attempt with a definite non-abort error (such as
// server_draining) settles that attempt atomically with claiming it, so a
// concurrent abort settles already-rejected batches with definite
// SessionClosedError instead of indefinite AbortedError.
//
// spec: r1 A6a
func TestAppendSessionDefiniteErrorSettledBeforeAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, abort := context.WithCancel(context.Background())
		defer abort()

		retryConfig := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
		stream := newTestStreamClientForAppend(retryConfig)
		written := make(chan struct{}, 1)
		var session *AppendSession
		var transport *transportAppendSession
		var closeOnce sync.Once
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport = newTransportSession(stream, &hookWriteCloser{
				onWrite: func() {
					select {
					case written <- struct{}{}:
					default:
					}
				},
				onClose: func() {
					// Runs inside failedSession.Close() right after
					// handleSessionError claims the attempt and before
					// handleClaimedSessionError runs.
					closeOnce.Do(func() {
						abort()
						<-session.closeDone
					})
				},
			})
			return transport, nil
		}

		var err error
		session, err = stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		<-written

		transport.errorsCh <- &ServerError{Status: http.StatusServiceUnavailable, Code: "server_draining", Message: "draining"}

		_, err = ticket.Ack(context.Background())
		var closedErr *SessionClosedError
		if !errors.As(err, &closedErr) {
			t.Fatalf("batch got %T (%v), want definite SessionClosedError", err, err)
		}
		if !hasNoSideEffects(err) {
			t.Fatalf("batch error %v has HasNoSideEffects() == false, want true", err)
		}
	})
}

// A planned handover on reconnect advice clears stale attemptStart timestamps
// from the old attempt so the T7c ack timer does not kill the new attempt while
// it is still connecting or awaiting its 200 OK response.
//
// spec: r1 T6a, T7c
func TestAppendSessionHandoverResetsAckTimerForNewAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			requestTimeout    = 300 * time.Millisecond
			connectionTimeout = 2 * time.Second
		)
		makeAck := func(seq uint64, advised bool) []byte {
			data, err := proto.Marshal(&pb.AppendAck{
				Start: &pb.StreamPosition{SeqNum: seq},
				End:   &pb.StreamPosition{SeqNum: seq + 1},
				Tail:  &pb.StreamPosition{SeqNum: seq + 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			frame := framing.CreateFrame(data, false, framing.CompressionNone)
			if advised {
				frame[3] |= 0x10
			}
			return frame
		}
		readOneFrameExact := func(r io.Reader) error {
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return err
			}
			length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
			if length > 1 {
				body := make([]byte, length-1)
				if _, err := io.ReadFull(r, body); err != nil {
					return err
				}
			}
			return nil
		}

		var attempts atomic.Int32
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempt := attempts.Add(1)
			respPR, respPW := io.Pipe()
			trace := httptrace.ContextClientTrace(req.Context())
			if attempt == 1 {
				if trace != nil && trace.GetConn != nil {
					trace.GetConn("pipe")
				}
				if trace != nil && trace.GotConn != nil {
					trace.GotConn(httptrace.GotConnInfo{})
				}
				// Let both batches queue before 200 OK stamps attemptStart on
				// both, then read ONLY Batch 1 and ack it with reconnect advice.
				time.Sleep(10 * time.Millisecond)
				go func() {
					defer respPW.Close()
					defer req.Body.Close()
					if err := readOneFrameExact(req.Body); err != nil {
						return
					}
					_, _ = respPW.Write(makeAck(0, true))
				}()
			} else {
				// Attempt 2 connects in 500ms (longer than requestTimeout=300ms,
				// well under connectionTimeout=2s). Without resetting
				// attemptStart on handover, the stale T7c timer fires at 300ms
				// while attempt 2 is still connecting.
				if trace != nil && trace.GetConn != nil {
					trace.GetConn("pipe")
				}
				select {
				case <-time.After(500 * time.Millisecond):
				case <-req.Context().Done():
					_ = respPW.Close()
					return nil, req.Context().Err()
				}
				if trace != nil && trace.GotConn != nil {
					trace.GotConn(httptrace.GotConnInfo{})
				}
				go func() {
					defer respPW.Close()
					defer req.Body.Close()
					if err := readOneFrameExact(req.Body); err != nil {
						return
					}
					_, _ = respPW.Write(makeAck(1, false))
				}()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       respPR,
				Request:    req,
			}, nil
		})

		stream := newFrameServedStreamClient(rt)
		stream.basinClient.requestTimeout = requestTimeout
		stream.basinClient.connectionTimeout = connectionTimeout
		retryConfig := &RetryConfig{MaxAttempts: 1}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		session, err := withRetry(t, stream, retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		t1, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
		if err != nil {
			t.Fatal(err)
		}
		t2, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("b")}}})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := t1.Ack(ctx); err != nil {
			t.Fatalf("batch 1 failed: %v", err)
		}
		ack2, err := t2.Ack(ctx)
		if err != nil {
			t.Fatalf("batch 2 failed on handover (stale ack timer?): %v", err)
		}
		if ack2.Start.SeqNum != 1 {
			t.Fatalf("batch 2 seq_num = %d, want 1", ack2.Start.SeqNum)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})
}
