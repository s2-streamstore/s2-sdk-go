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
		ConnectionTimeout: new(connectionTimeout),
		RequestTimeout:    new(50 * time.Millisecond),
		RetryConfig:       &RetryConfig{MaxAttempts: new(1)},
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
		retryConfig := &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)}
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
		session, transport, entries := newAppendAckDrainSession(t, &RetryConfig{MaxAttempts: new(1)}, 1)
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
// on, not only the oldest. An ack timeout retires the attempt's connection
// for new requests.
//
// spec: r1 T7, T7c
func TestAppendSessionTimesEveryBatchSentBeforeResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestTimeout = 5 * time.Second
		server := &scriptedAppendServer{t: t, delay: time.Second}
		pool := newSpreadTransport(func() http.RoundTripper { return server })
		stream := newScriptedStreamClient(pool)
		stream.basinClient.requestTimeout = requestTimeout
		retryConfig := &RetryConfig{MaxAttempts: new(1)}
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
		if n := pool.entryCount("http://example.com"); n != 0 {
			t.Fatalf("timed-out connection still in the pool (%d entries)", n)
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
		retryConfig := &RetryConfig{MaxAttempts: new(1)}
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
		retryConfig := &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)}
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
