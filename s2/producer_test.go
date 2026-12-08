package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

var producerRecord = AppendRecord{Body: []byte("x")}

// newTestProducer returns a Producer whose session writes each attempt to a
// fake request, and a function that returns the request the next batch is
// written to, once it is written. Batches wait for more records for an hour
// unless opts sets Linger.
func newTestProducer(t *testing.T, ctx context.Context, opts *ProducerOptions) (*Producer, func() *transportAppendSession) {
	t.Helper()
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 1})
	transports := make(chan *transportAppendSession, 4)
	written := make(chan struct{}, 64)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: written})
		transport.acksCh = make(chan *AppendAck, 64)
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
	if opts == nil {
		opts = &ProducerOptions{}
	}
	if opts.Linger == nil {
		opts.Linger = Ptr(time.Hour)
	}
	producer, err := stream.Producer(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closed := make(chan struct{})
		go func() {
			_ = producer.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Error("Close did not return")
		}
	})
	return producer, nextWrite
}

func waitTail(producer *Producer) chan struct{} {
	producer.waitMu.Lock()
	defer producer.waitMu.Unlock()
	return producer.waitTail
}

// waitForQueued waits until a Submit after the one that set tail is waiting
// its turn, and returns its place in the queue.
func waitForQueued(t *testing.T, ctx context.Context, producer *Producer, tail chan struct{}) chan struct{} {
	t.Helper()
	for {
		if next := waitTail(producer); next != tail {
			return next
		}
		if ctx.Err() != nil {
			t.Fatal("Submit did not start waiting")
		}
		time.Sleep(time.Millisecond)
	}
}

// ackRange acks a batch of count records starting at seq.
func ackRange(seq, count uint64) *AppendAck {
	return &AppendAck{
		Start: StreamPosition{SeqNum: seq},
		End:   StreamPosition{SeqNum: seq + count},
		Tail:  StreamPosition{SeqNum: seq + count},
	}
}

func submitRecords(t *testing.T, ctx context.Context, producer *Producer, n int) []*RecordTicket {
	t.Helper()
	tickets := make([]*RecordTicket, n)
	for i := range tickets {
		ticket, err := producer.Submit(ctx, producerRecord)
		if err != nil {
			t.Fatal(err)
		}
		tickets[i] = ticket
	}
	return tickets
}

// Each record's ack carries its own seq_num and its batch's ack, and Flush
// waits for every batch before it.
//
// spec: r1 A6, A7
func TestProducerRecordAcks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{MaxBatchRecords: 2})
	tickets := submitRecords(t, ctx, producer, 3)
	flushed := make(chan error, 1)
	go func() { flushed <- producer.Flush(ctx) }()

	transport := nextWrite()
	nextWrite()
	first, second := ackRange(40, 2), ackRange(42, 1)
	transport.acksCh <- first
	select {
	case err := <-flushed:
		t.Fatalf("Flush returned with the second batch unacked: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	transport.acksCh <- second
	if err := <-flushed; err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	for i, ticket := range tickets {
		ack, err := ticket.Ack(ctx)
		if err != nil {
			t.Fatal(err)
		}
		batch := first
		if i == 2 {
			batch = second
		}
		if ack.SeqNum != uint64(40+i) || ack.Batch != *batch {
			t.Fatalf("record %d: got %+v", i, ack)
		}
	}
	if got := producer.AckedRecords(); got != 3 {
		t.Fatalf("expected 3 acked records, got %d", got)
	}
}

// wireRecorder is an append request that decodes each batch written to it.
// Writes wait until releaseWrites, so batches accepted meanwhile queue behind
// the first.
type wireRecorder struct {
	release     chan struct{}
	releaseOnce sync.Once
	inputs      chan string
}

func newWireRecorder(t *testing.T) *wireRecorder {
	w := &wireRecorder{release: make(chan struct{}), inputs: make(chan string, 16)}
	t.Cleanup(w.releaseWrites)
	return w
}

func (w *wireRecorder) releaseWrites() {
	w.releaseOnce.Do(func() { close(w.release) })
}

// Write records a batch as its match_seq_num, fencing token, and bodies.
func (w *wireRecorder) Write(p []byte) (int, error) {
	<-w.release
	frame, err := internalframing.NewFrameReader(bytes.NewReader(p)).ReadFrame()
	if err != nil {
		return 0, err
	}
	payload, err := frame.DecompressedBody()
	if err != nil {
		return 0, err
	}
	var input pb.AppendInput
	if err := proto.Unmarshal(payload, &input); err != nil {
		return 0, err
	}
	bodies := make([]string, 0, len(input.Records))
	for _, record := range input.Records {
		bodies = append(bodies, string(record.Body))
	}
	desc := fmt.Sprint(bodies)
	if input.MatchSeqNum != nil {
		desc = fmt.Sprintf("match=%d %s", *input.MatchSeqNum, desc)
	}
	if input.FencingToken != nil {
		desc = fmt.Sprintf("fence=%s %s", *input.FencingToken, desc)
	}
	w.inputs <- desc
	return len(p), nil
}

func (w *wireRecorder) Close() error { return nil }

// sent returns the next n batches written.
func (w *wireRecorder) sent(t *testing.T, ctx context.Context, n int) []string {
	t.Helper()
	got := make([]string, n)
	for i := range got {
		select {
		case got[i] = <-w.inputs:
		case <-ctx.Done():
			t.Fatalf("only %d of %d batches were sent: %v", i, n, got[:i])
		}
	}
	return got
}

// newRecordedStream returns a stream whose append session writes to w and
// reads acks from the returned channel.
func newRecordedStream(w *wireRecorder) (*StreamClient, chan *AppendAck) {
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 1})
	transport := newTransportSession(stream, w)
	transport.acksCh = make(chan *AppendAck, 16)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return transport, nil
	}
	return stream, transport.acksCh
}

// Batches and records reach the stream in the order they were accepted, and
// a Producer sets its options on every batch it sends.
//
// spec: r1 A3b, A4b
func TestAppendsAreSentInAcceptanceOrder(t *testing.T) {
	t.Run("session", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		w := newWireRecorder(t)
		stream, acks := newRecordedStream(w)
		session, err := withRetry(t, stream, &RetryConfig{MaxAttempts: 1}).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		for _, body := range []string{"a", "b", "c"} {
			if _, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte(body)}}}); err != nil {
				t.Fatal(err)
			}
		}
		w.releaseWrites()
		got := w.sent(t, ctx, 3)
		if want := []string{"[a]", "[b]", "[c]"}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("sent %q, want %q", got, want)
		}
		for seq := range uint64(3) {
			acks <- ackRange(seq, 1)
		}
	})
	t.Run("producer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		w := newWireRecorder(t)
		stream, acks := newRecordedStream(w)
		producer, err := withRetry(t, stream, &RetryConfig{MaxAttempts: 1}).Producer(ctx, &ProducerOptions{
			Linger:          Ptr(time.Hour),
			MaxBatchRecords: 2,
			FencingToken:    Ptr("f"),
			MatchSeqNum:     Uint64(5),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer producer.Close()
		for i := range 5 {
			if _, err := producer.Submit(ctx, AppendRecord{Body: []byte(fmt.Sprint(i))}); err != nil {
				t.Fatal(err)
			}
		}
		flushed := make(chan error, 1)
		go func() { flushed <- producer.Flush(ctx) }()
		w.releaseWrites()
		got := w.sent(t, ctx, 3)
		if want := []string{"fence=f match=5 [0 1]", "fence=f match=7 [2 3]", "fence=f match=9 [4]"}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("sent %q, want %q", got, want)
		}
		acks <- ackRange(5, 2)
		acks <- ackRange(7, 2)
		acks <- ackRange(9, 1)
		if err := <-flushed; err != nil {
			t.Fatal(err)
		}
	})
}

// spec: r1 C11
func TestProducerConcurrentSubmitsAreGapless(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{MaxBatchRecords: 1})
	const total = 20
	tickets := make(chan *RecordTicket, total)
	var wg sync.WaitGroup
	for range total {
		wg.Go(func() {
			ticket, err := producer.Submit(ctx, producerRecord)
			if err != nil {
				t.Error(err)
				return
			}
			tickets <- ticket
		})
	}
	for seq := range uint64(total) {
		nextWrite().acksCh <- ackRange(seq, 1)
	}
	wg.Wait()
	close(tickets)
	seen := make(map[uint64]bool)
	for ticket := range tickets {
		ack, err := ticket.Ack(ctx)
		if err != nil {
			t.Fatal(err)
		}
		seen[ack.SeqNum] = true
	}
	for seq := range uint64(total) {
		if !seen[seq] {
			t.Fatalf("no record got seq_num %d", seq)
		}
	}
}

// A batch is sent once Linger has passed since its first record, and on the
// next timer tick with no Linger.
//
// spec: r1 A5
func TestProducerLinger(t *testing.T) {
	for _, linger := range []time.Duration{0, 100 * time.Millisecond} {
		t.Run(linger.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{Linger: Ptr(linger)})
			start := time.Now()
			submitRecords(t, ctx, producer, 1)
			nextWrite()
			if elapsed := time.Since(start); elapsed < linger || (linger == 0 && elapsed > 50*time.Millisecond) {
				t.Fatalf("batch sent after %v with linger %v", elapsed, linger)
			}
		})
	}
}

// A canceled Submit waiting for capacity accepts nothing, and a later Submit
// still waits behind an earlier one, even when it would fit.
//
// spec: r1 A4a, A4c
func TestProducerCanceledSubmitWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const half = 512 * 1024
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{
		MaxBatchRecords: 1,
		MaxBatchBytes:   half,
		MaxUnackedBytes: 2 * half,
	})
	// Leave 1000 bytes free: too few for big, enough for small.
	for range 2 {
		if _, err := producer.Submit(ctx, AppendRecord{Body: make([]byte, half-8-500)}); err != nil {
			t.Fatal(err)
		}
	}
	big := AppendRecord{Body: make([]byte, half-8)}
	small := AppendRecord{Body: make([]byte, 100)}
	tail := waitTail(producer)

	first := make(chan error, 1)
	go func() {
		_, err := producer.Submit(ctx, big)
		first <- err
	}()
	tail = waitForQueued(t, ctx, producer, tail)
	waitCtx, cancelWait := context.WithCancel(ctx)
	canceled := make(chan error, 1)
	go func() {
		_, err := producer.Submit(waitCtx, big)
		canceled <- err
	}()
	tail = waitForQueued(t, ctx, producer, tail)
	next := make(chan error, 1)
	go func() {
		_, err := producer.Submit(ctx, small)
		next <- err
	}()
	waitForQueued(t, ctx, producer, tail)
	cancelWait()
	if err := <-canceled; !isAborted(err, context.Canceled) || !hasNoSideEffects(err) {
		t.Fatalf("expected a definite AbortedError, got %v", err)
	}
	if got := producer.UnackedRecords(); got != 2 {
		t.Fatalf("the canceled Submit changed unacked records to %d", got)
	}
	select {
	case err := <-next:
		t.Fatalf("the later Submit got capacity before the earlier one: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	nextWrite().acksCh <- ackRange(0, 1)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-next; err != nil {
		t.Fatal(err)
	}
}

// Close fails a Submit waiting for capacity at once, without waiting for
// acks.
//
// spec: r1 A4c
func TestProducerCloseFailsWaitingSubmit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const half = 512 * 1024
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{
		MaxBatchRecords: 1,
		MaxBatchBytes:   half,
		MaxUnackedBytes: 2 * half,
	})
	big := AppendRecord{Body: make([]byte, half-8)}
	submitted := make([]*RecordTicket, 0, 2)
	for range 2 {
		ticket, err := producer.Submit(ctx, big)
		if err != nil {
			t.Fatal(err)
		}
		submitted = append(submitted, ticket)
	}
	transport := nextWrite()
	nextWrite()
	tail := waitTail(producer)
	waiting := make(chan error, 1)
	go func() {
		_, err := producer.Submit(ctx, big)
		waiting <- err
	}()
	waitForQueued(t, ctx, producer, tail)
	closed := make(chan error, 1)
	go func() { closed <- producer.Close() }()
	select {
	case err := <-waiting:
		if !errors.As(err, new(*SessionClosedError)) {
			t.Fatalf("expected SessionClosedError, got %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Close did not fail the waiting Submit")
	}
	select {
	case err := <-closed:
		t.Fatalf("Close returned with records unacked: %v", err)
	default:
	}
	transport.acksCh <- ackRange(0, 1)
	transport.acksCh <- ackRange(1, 1)
	if err := <-closed; err != nil {
		t.Fatalf("expected a clean close, got %v", err)
	}
	for _, ticket := range submitted {
		if _, err := ticket.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// A batch sent after the session failed, before the Producer saw the
// failure, fails like records still waiting in the partial batch.
//
// spec: r1 A6a, A8b
func TestProducerBatchRefusedByFailedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, _ := newTestProducer(t, ctx, nil)
	tickets := submitRecords(t, ctx, producer, 1)
	// Holding mu keeps the Producer from seeing the failure until the batch
	// is sent.
	producer.mu.Lock()
	producer.session.failAllInflight(makeConnectionLostError(nil, "test"))
	producer.sendLocked()
	producer.mu.Unlock()

	_, err := tickets[0].Ack(ctx)
	if !errors.As(err, new(*SessionClosedError)) || !hasNoSideEffects(err) {
		t.Fatalf("expected a definite SessionClosedError, got %T %v", err, err)
	}
	if producer.IsOpen() || producer.UnackedBytes() != 0 || producer.UnackedRecords() != 0 {
		t.Fatal("the refused batch left the Producer open or its counts unzeroed")
	}
}

// Flush returns nil once covered records are acknowledged, even if the
// Producer was aborted afterwards.
//
// spec: r1 A7, A8c
func TestProducerFlushAfterAbort(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	openCtx, abort := context.WithCancel(ctx)
	producer, nextWrite := newTestProducer(t, openCtx, nil)
	tickets := submitRecords(t, ctx, producer, 1)
	flushed := make(chan error, 1)
	go func() { flushed <- producer.Flush(ctx) }()
	nextWrite().acksCh <- ackRange(0, 1)
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}
	if _, err := tickets[0].Ack(ctx); err != nil {
		t.Fatal(err)
	}

	abort()
	for producer.IsOpen() {
		if ctx.Err() != nil {
			t.Fatal("the abort did not close the Producer")
		}
		time.Sleep(time.Millisecond)
	}
	if err := producer.Flush(ctx); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	// Nothing was pending when the Producer was aborted (spec A8).
	if err := producer.Close(); err != nil {
		t.Fatalf("expected a clean close, got %v", err)
	}
}

// Canceling Flush ends only its wait.
//
// spec: r1 T8
func TestProducerCanceledFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, nil)
	submitRecords(t, ctx, producer, 1)
	waitCtx, cancelWait := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelWait()
	if err := producer.Flush(waitCtx); !isAborted(err, context.DeadlineExceeded) {
		t.Fatalf("expected an AbortedError, got %v", err)
	}
	if !producer.IsOpen() {
		t.Fatal("canceling Flush closed the Producer")
	}
	nextWrite().acksCh <- ackRange(0, 1)
	if err := producer.Flush(ctx); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// Errors from the Producer, and from the session it owns, name the Producer.
//
// spec: r1 E7
func TestProducerErrorsNameTheProducer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{MaxBatchRecords: 1})
	_, err := producer.Submit(ctx, AppendRecord{Body: make([]byte, 2*1024*1024)})
	if want := "producer (stream=test): "; err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("expected the message to start with %q, got %v", want, err)
	}
	tickets := submitRecords(t, ctx, producer, 1)
	nextWrite().errorsCh <- &ServerError{Status: 403, Code: "permission_denied", Message: "no"}
	_, err = tickets[0].Ack(ctx)
	if want := "producer (stream=test): "; err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("expected the message to start with %q, got %v", want, err)
	}
}

// spec: r1 A5
func TestProducerZeroLingerGroupsRecordsSubmittedBeforeItsTimer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{Linger: Ptr(time.Duration(0))})
	timers := make(chan func(), 1)
	producer.mu.Lock()
	producer.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		timers <- f
		return time.NewTimer(time.Hour)
	}
	producer.mu.Unlock()

	submitRecords(t, ctx, producer, 3)
	producer.mu.Lock()
	sent := producer.partial == nil
	producer.mu.Unlock()
	if sent {
		t.Fatal("sent the batch before its timer ran")
	}
	(<-timers)()
	nextWrite()
	producer.session.inflightMu.RLock()
	defer producer.session.inflightMu.RUnlock()
	if len(producer.session.inflightQueue) != 1 || len(producer.session.inflightQueue[0].input.Records) != 3 {
		t.Fatal("want one batch of 3 records")
	}
}

// A record that fills its batch sends it at once, with no linger timer.
//
// spec: r1 A5
func TestProducerSendsAFullBatchWithoutATimer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	producer, nextWrite := newTestProducer(t, ctx, &ProducerOptions{MaxBatchRecords: 1, Linger: Ptr(time.Duration(0))})
	producer.mu.Lock()
	producer.afterFunc = func(time.Duration, func()) *time.Timer {
		t.Error("started a linger timer for a full batch")
		return time.NewTimer(time.Hour)
	}
	producer.mu.Unlock()

	submitRecords(t, ctx, producer, 2)
	nextWrite()
	nextWrite()
}

// Submitting to an idle Producer immediately after its context is canceled or
// its client is closed fails with SessionClosedError without accepting the
// record, and Close still reports a clean idle abort (nil).
//
// spec: r1 A4c, A8, A8c
func TestProducerSubmitImmediatelyAfterAbortRejectsWithoutAccepting(t *testing.T) {
	t.Run("context cancel", func(t *testing.T) {
		for i := range 200 {
			func() {
				openCtx, abort := context.WithCancel(context.Background())
				defer abort()
				producer, _ := newTestProducer(t, openCtx, nil)
				defer producer.Close()
				abort()

				_, err := producer.Submit(context.Background(), producerRecord)
				var closedErr *SessionClosedError
				if !errors.As(err, &closedErr) {
					t.Fatalf("iter %d: Submit after abort returned %T (%v), want SessionClosedError", i, err, err)
				}
				if closedErr.Failure() != nil {
					t.Fatalf("iter %d: idle abort SessionClosedError.Failure() = %v, want nil", i, closedErr.Failure())
				}
				if producer.IsOpen() {
					t.Fatalf("iter %d: Producer still reports IsOpen() == true after abort", i)
				}
				if closeErr := producer.Close(); closeErr != nil {
					t.Fatalf("iter %d: Close on idle aborted Producer returned %v, want nil", i, closeErr)
				}
			}()
		}
	})

	t.Run("client close", func(t *testing.T) {
		for i := range 50 {
			func() {
				client := newTestClient(t, nil)
				defer client.Close()
				producer, err := client.Basin("test-basin").Stream("test-stream").Producer(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer producer.Close()
				_ = client.Close()

				_, err = producer.Submit(context.Background(), producerRecord)
				var closedErr *SessionClosedError
				if !errors.As(err, &closedErr) {
					t.Fatalf("iter %d: Submit after Client.Close returned %T (%v), want SessionClosedError", i, err, err)
				}
				if closedErr.Failure() != nil {
					t.Fatalf("iter %d: idle Client.Close SessionClosedError.Failure() = %v, want nil", i, closedErr.Failure())
				}
				if producer.IsOpen() {
					t.Fatalf("iter %d: Producer still reports IsOpen() == true after Client.Close", i)
				}
				if closeErr := producer.Close(); closeErr != nil {
					t.Fatalf("iter %d: Close on idle Producer after Client.Close returned %v, want nil", i, closeErr)
				}
			}()
		}
	})

	t.Run("inflight record preserves abort failure", func(t *testing.T) {
		for i := range 100 {
			func() {
				openCtx, abort := context.WithCancel(context.Background())
				defer abort()
				producer, nextWrite := newTestProducer(t, openCtx, &ProducerOptions{MaxBatchRecords: 1})
				defer producer.Close()
				ticket, err := producer.Submit(context.Background(), producerRecord)
				if err != nil {
					t.Fatal(err)
				}
				nextWrite()
				abort()

				_, err = producer.Submit(context.Background(), producerRecord)
				var closedErr *SessionClosedError
				if !errors.As(err, &closedErr) {
					t.Fatalf("iter %d: Submit after abort returned %T (%v), want SessionClosedError", i, err, err)
				}
				var abortedErr *AbortedError
				if !errors.As(closedErr.Failure(), &abortedErr) {
					t.Fatalf("iter %d: SessionClosedError.Failure() = %T (%v), want AbortedError", i, closedErr.Failure(), closedErr.Failure())
				}
				if _, ackErr := ticket.Ack(context.Background()); !errors.As(ackErr, &abortedErr) {
					t.Fatalf("iter %d: inflight record Ack = %T (%v), want AbortedError", i, ackErr, ackErr)
				}
				if closeErr := producer.Close(); !errors.As(closeErr, &abortedErr) {
					t.Fatalf("iter %d: Close returned %T (%v), want AbortedError", i, closeErr, closeErr)
				}
			}()
		}
	})
}
