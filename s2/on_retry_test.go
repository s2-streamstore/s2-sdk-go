package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// retryEvents records the events OnRetry receives.
type retryEvents struct {
	mu     sync.Mutex
	events []RetryEvent
}

func (r *retryEvents) record(event RetryEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *retryEvents) get() []RetryEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RetryEvent(nil), r.events...)
}

const testRetryBasin = BasinName("my-basin")

// expectEvents checks each event's fields and that its error is the
// failed attempt's 503, labeled with the call.
func expectEvents(t *testing.T, got []RetryEvent, operation string, maxAttempts int, attempts ...int) {
	t.Helper()
	if len(got) != len(attempts) {
		t.Fatalf("got %d events %+v, want attempts %v", len(got), got, attempts)
	}
	for i, event := range got {
		var serverErr *ServerError
		if event.Operation != operation || event.Basin != testRetryBasin || event.Stream != "s" ||
			event.Attempt != attempts[i] || event.MaxAttempts != maxAttempts || event.Delay != 0 ||
			!errors.As(event.Err, &serverErr) || serverErr.Status != http.StatusServiceUnavailable ||
			serverErr.call.op.operation != operation {
			t.Fatalf("event %d: got %+v, want %s attempt %d of %d with its 503", i, event, operation, attempts[i], maxAttempts)
		}
	}
}

func unavailable(req *http.Request) *http.Response {
	resp := jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`)
	resp.Request = req
	return resp
}

func unavailableWithRetryAfter(req *http.Request, retryAfterMs string) *http.Response {
	resp := unavailable(req)
	resp.Header.Set("retry-after-ms", retryAfterMs)
	return resp
}

// newRetryClient returns a client whose calls and sessions go to respond,
// with the given retry settings and no backoff unless they set one.
func newRetryClient(t *testing.T, retry RetryConfig, respond func(attempt int, req *http.Request) *http.Response) *Client {
	t.Helper()
	var requests atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return respond(int(requests.Add(1)), req), nil
	})
	if retry.MinBaseDelay == nil {
		retry.MinBaseDelay, retry.MaxBaseDelay = new(time.Duration(0)), new(time.Duration(0))
	}
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, RetryConfig: &retry})
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}
	return client
}

// OnRetry is called before each retry with the failed attempt, and never for
// an attempt that isn't retried.
//
// spec: r1 T11
func TestOnRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("unary scopes and retry-after", func(t *testing.T) {
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			switch attempt {
			case 1:
				return unavailableWithRetryAfter(req, "15")
			case 2:
				resp := jsonResponse(http.StatusOK, "", `{"basins":[],"has_more":false}`)
				resp.Request = req
				return resp
			case 3, 4, 5:
				return unavailable(req)
			default:
				resp := jsonResponse(http.StatusNotFound, "", `{"code":"stream_not_found","message":"missing"}`)
				resp.Request = req
				return resp
			}
		})
		if _, err := client.Basins.List(ctx, nil); err != nil {
			t.Fatalf("ListBasins: %v", err)
		}
		if _, err := client.Basin("my-basin").Streams.List(ctx, nil); err == nil {
			t.Fatal("expected ListStreams to fail")
		}
		if _, err := client.Basin("my-basin").Stream("s").CheckTail(ctx); err == nil {
			t.Fatal("expected CheckTail to fail with 404")
		}

		got := events.get()
		if len(got) != 3 {
			t.Fatalf("got %d events %+v, want 3", len(got), got)
		}
		if got[0].Operation != "list_basins" || got[0].Basin != "" || got[0].Stream != "" ||
			got[0].Attempt != 1 || got[0].MaxAttempts != 3 || got[0].Delay != 15*time.Millisecond ||
			!got[0].Err.IsRetryable() || !got[0].Err.HasNoSideEffects() {
			t.Fatalf("event 0: got %+v, want list_basins attempt 1 of 3 with 15ms delay", got[0])
		}
		for i, wantAttempt := range []int{1, 2} {
			ev := got[i+1]
			if ev.Operation != "list_streams" || ev.Basin != testRetryBasin || ev.Stream != "" ||
				ev.Attempt != wantAttempt || ev.MaxAttempts != 3 || ev.Delay != 0 {
				t.Fatalf("event %d: got %+v, want list_streams attempt %d of 3", i+1, ev, wantAttempt)
			}
		}
	})

	for _, tc := range []struct {
		operation string
		call      func(*StreamClient)
	}{
		{"check_tail", func(stream *StreamClient) { _, _ = stream.CheckTail(ctx) }},
		{"append", func(stream *StreamClient) {
			_, _ = stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		}},
		{"read_session", func(stream *StreamClient) {
			session, err := stream.ReadSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if session.Next() {
				t.Fatal("unexpected record")
			}
		}},
		{"append_session", func(stream *StreamClient) {
			if err := appendOne(ctx, stream); err == nil {
				t.Fatal("expected the append to fail")
			}
		}},
	} {
		t.Run(tc.operation+" before the backoff", func(t *testing.T) {
			const backoff = 40 * time.Millisecond
			var events retryEvents
			var mu sync.Mutex
			var calledAt, retriedAt time.Time
			client := newRetryClient(t, RetryConfig{
				MaxAttempts:  new(2),
				MinBaseDelay: new(backoff),
				MaxBaseDelay: new(backoff),
				OnRetry: func(e RetryEvent) {
					mu.Lock()
					calledAt = time.Now()
					mu.Unlock()
					events.record(e)
				},
			}, func(attempt int, req *http.Request) *http.Response {
				if attempt == 2 {
					mu.Lock()
					retriedAt = time.Now()
					mu.Unlock()
				}
				return unavailable(req)
			})
			tc.call(client.Basin("my-basin").Stream("s"))

			got := events.get()
			if len(got) != 1 {
				t.Fatalf("got %d events %+v, want 1", len(got), got)
			}
			event := got[0]
			var serverErr *ServerError
			if event.Operation != tc.operation || event.Basin != testRetryBasin || event.Stream != "s" ||
				event.Attempt != 1 || event.MaxAttempts != 2 ||
				!errors.As(event.Err, &serverErr) || serverErr.Status != http.StatusServiceUnavailable ||
				serverErr.call.op.operation != tc.operation {
				t.Fatalf("got %+v, want %s attempt 1 of 2 with its 503", event, tc.operation)
			}
			// The delay is the backoff plus up to as much again in jitter.
			if event.Delay < backoff || event.Delay > 2*backoff {
				t.Fatalf("got delay %v, want %v to %v", event.Delay, backoff, 2*backoff)
			}
			mu.Lock()
			elapsed := retriedAt.Sub(calledAt)
			zero := calledAt.IsZero()
			mu.Unlock()
			if zero || elapsed < event.Delay {
				t.Fatalf("retried %v after OnRetry, want at least its delay %v", elapsed, event.Delay)
			}
		})
	}

	t.Run("unbounded unary read", func(t *testing.T) {
		batch, err := proto.Marshal(&pb.ReadBatch{Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(1), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			if attempt < 3 {
				return unavailable(req)
			}
			header := http.Header{"Content-Type": {"application/protobuf"}}
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(batch)), Request: req}
		})
		got, err := client.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{RetryPolicy: ReadRetryPolicyUnbounded})
		if err != nil || len(got.Records) != 1 {
			t.Fatalf("got %v, %v, want one record", got, err)
		}
		expectEvents(t, events.get(), "read", 0, 1, 2)
	})

	t.Run("derived handles", func(t *testing.T) {
		var parent, own retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: parent.record}, func(_ int, req *http.Request) *http.Response {
			return unavailable(req)
		})
		inherits, err := client.Basin("my-basin").Stream("s").WithRetryConfig(&RetryConfig{MaxAttempts: new(3)})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = inherits.CheckTail(ctx)
		expectEvents(t, parent.get(), "check_tail", 3, 1, 2)

		replaces, err := inherits.WithRetryConfig(&RetryConfig{OnRetry: own.record})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = replaces.CheckTail(ctx)
		expectEvents(t, own.get(), "check_tail", 3, 1, 2)
		if got := len(parent.get()); got != 2 {
			t.Fatalf("parent's OnRetry ran %d times, want 2: a derived OnRetry replaces it", got)
		}
	})

	t.Run("panic", func(t *testing.T) {
		calls := 0
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: func(RetryEvent) {
			calls++
			panic("observer bug")
		}}, func(attempt int, req *http.Request) *http.Response {
			if attempt < 3 {
				return unavailable(req)
			}
			resp := jsonResponse(http.StatusOK, "", `{"tail":{"seq_num":42,"timestamp":7}}`)
			resp.Request = req
			return resp
		})
		tail, err := client.Basin("my-basin").Stream("s").CheckTail(ctx)
		if err != nil || tail.SeqNum != 42 || calls != 2 {
			t.Fatalf("got %v, %v after %d calls, want tail 42 after 2", tail, err, calls)
		}
	})

	readBatch, err := proto.Marshal(&pb.ReadBatch{
		Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("x")}},
		Tail:    &pb.StreamPosition{SeqNum: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		operation   string
		policy      ReadRetryPolicy
		maxAttempts int
		readOne     func(*StreamClient, *ReadOptions) error
	}{
		{
			name: "read session", operation: "read_session", policy: ReadRetryPolicyBudgeted, maxAttempts: 3,
			readOne: func(stream *StreamClient, opts *ReadOptions) error {
				session, err := stream.ReadSession(ctx, opts)
				if err != nil {
					return err
				}
				defer session.Close()
				if !session.Next() {
					return fmt.Errorf("Next: %w", session.Err())
				}
				return nil
			},
		},
		{
			name: "unbounded read batch session", operation: "read_batch_session", policy: ReadRetryPolicyUnbounded, maxAttempts: 0,
			readOne: func(stream *StreamClient, opts *ReadOptions) error {
				session, err := stream.ReadBatchSession(ctx, opts)
				if err != nil {
					return err
				}
				defer session.Close()
				if !session.Next() {
					return fmt.Errorf("Next: %w", session.Err())
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events retryEvents
			client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
				if attempt < 3 {
					return unavailable(req)
				}
				frame := internalframing.CreateFrame(readBatch, false, internalframing.CompressionNone)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(frame)), Request: req}
			})
			if err := tc.readOne(client.Basin("my-basin").Stream("s"), &ReadOptions{RetryPolicy: tc.policy}); err != nil {
				t.Fatal(err)
			}
			expectEvents(t, events.get(), tc.operation, tc.maxAttempts, 1, 2)
		})
	}

	t.Run("read session after progress and handovers", func(t *testing.T) {
		record := func(seqNum uint64, advised bool) []byte {
			batch, err := proto.Marshal(&pb.ReadBatch{
				Records: []*pb.SequencedRecord{{SeqNum: seqNum, Body: []byte("x")}},
				Tail:    &pb.StreamPosition{SeqNum: 100},
			})
			if err != nil {
				t.Fatal(err)
			}
			frame := internalframing.CreateFrame(batch, false, internalframing.CompressionNone)
			if advised {
				frame[3] |= 0x10 // s2s reconnect-advised flag
			}
			return frame
		}
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			var body []byte
			switch attempt {
			case 1:
				return unavailable(req)
			case 2:
				// Progress, then a failure: the budget starts over (spec T5a).
				body = append(record(0, false), terminalFrame("unavailable")...)
			case 3:
				// Reconnect advice is a planned handover, not a retry (spec T6a).
				body = record(1, true)
			case 4:
				// A drain after progress is a planned handover, not a retry (spec T6).
				body = append(record(2, false), terminalFrame("server_draining")...)
			case 5:
				// A drain without prior progress counts as a retry (spec T6).
				body = terminalFrame("server_draining")
			default:
				body = record(3, false)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: req}
		})
		session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		for want := range uint64(4) {
			if !session.Next() || session.Record().SeqNum != want {
				t.Fatalf("got record %v, %v, want %d", session.Record().SeqNum, session.Err(), want)
			}
		}
		got := events.get()
		expectEvents(t, got, "read_session", 3, 1, 1, 1)
		var serverErr *ServerError
		if !errors.As(got[2].Err, &serverErr) || serverErr.Code != string(ErrorCodeServerDraining) {
			t.Fatalf("event 2: got %v, want server_draining", got[2].Err)
		}
	})

	for _, tc := range []struct {
		name      string
		operation string
		scripts   []appendScript
		run       func(context.Context, *StreamClient) error
		attempts  []int
	}{
		{"append session", "append_session", []appendScript{nil, ackThen(t, 0, nil)}, appendOne, []int{1}},
		{"producer", "producer", []appendScript{nil, ackThen(t, 0, nil)}, produceOne, []int{1}},
		// A drain after progress is a planned handover, not a retry, even
		// with a batch unacked (spec T6).
		{"append session drain after progress", "append_session", []appendScript{
			drainAfterAck(t), ackThen(t, 1, nil),
		}, appendTwo, nil},
		// A request that ends with nothing unacked isn't retried (spec T9).
		{"append session idle ending", "append_session", []appendScript{
			ackThen(t, 0, terminalFrame("unavailable")),
		}, appendOne, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events retryEvents
			var server sync.WaitGroup
			t.Cleanup(server.Wait)
			client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
				if attempt > len(tc.scripts) || tc.scripts[attempt-1] == nil {
					return unavailable(req)
				}
				script := tc.scripts[attempt-1]
				body, writer := io.Pipe()
				server.Go(func() {
					if script(internalframing.NewFrameReader(req.Body), writer) {
						_ = writer.Close()
					}
					_, _ = io.Copy(io.Discard, req.Body)
					<-req.Context().Done()
					_ = writer.CloseWithError(req.Context().Err())
				})
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
			})
			if err := tc.run(ctx, client.Basin("my-basin").Stream("s")); err != nil {
				t.Fatal(err)
			}
			expectEvents(t, events.get(), tc.operation, 2, tc.attempts...)
		})
	}

	t.Run("draining producer close", func(t *testing.T) {
		var events retryEvents
		var server sync.WaitGroup
		t.Cleanup(server.Wait)
		firstArrived := make(chan struct{})
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
		defer release()
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			if attempt == 1 {
				close(firstArrived)
				select {
				case <-releaseFirst:
				case <-req.Context().Done():
				}
				return unavailable(req)
			}
			body, writer := io.Pipe()
			server.Go(func() {
				if ackThen(t, 0, nil)(internalframing.NewFrameReader(req.Body), writer) {
					_ = writer.Close()
				}
				_, _ = io.Copy(io.Discard, req.Body)
				<-req.Context().Done()
				_ = writer.CloseWithError(req.Context().Err())
			})
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
		})
		producer, err := client.Basin("my-basin").Stream("s").Producer(ctx, &ProducerOptions{Linger: new(time.Duration(0))})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("drain")})
		if err != nil {
			t.Fatal(err)
		}
		<-firstArrived
		closeErrCh := make(chan error, 1)
		go func() { closeErrCh <- producer.Close() }()
		deadline := time.Now().Add(2 * time.Second)
		for producer.State().Status != AppendSessionStatusClosing {
			if time.Now().After(deadline) {
				t.Fatal("producer never entered closing state")
			}
			time.Sleep(time.Millisecond)
		}
		release()
		if err := <-closeErrCh; err != nil {
			t.Fatalf("Close: %v", err)
		}
		ack, err := ticket.Ack(ctx)
		if err != nil || ack.SeqNum != 0 {
			t.Fatalf("Ack: got %v, %v, want seq 0", ack, err)
		}
		expectEvents(t, events.get(), "producer", 2, 1)
	})

	t.Run("abort and close inside OnRetry", func(t *testing.T) {
		t.Run("unary client close", func(t *testing.T) {
			var requests atomic.Int32
			var client *Client
			client = newRetryClient(t, RetryConfig{
				MaxAttempts: new(3),
				OnRetry:     func(RetryEvent) { _ = client.Close() },
			}, func(_ int, req *http.Request) *http.Response {
				requests.Add(1)
				return unavailableWithRetryAfter(req, "30000")
			})
			_, err := client.Basin("my-basin").Stream("s").CheckTail(ctx)
			var aborted *AbortedError
			if !errors.As(err, &aborted) {
				t.Fatalf("got %v, want *AbortedError", err)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("sent %d requests, want 1", got)
			}
		})

		t.Run("read session close", func(t *testing.T) {
			var requests atomic.Int32
			var session *ReadSession
			var sawOpen bool
			client := newRetryClient(t, RetryConfig{
				MaxAttempts: new(3),
				OnRetry: func(RetryEvent) {
					sawOpen = session.IsOpen()
					_ = session.Close()
				},
			}, func(_ int, req *http.Request) *http.Response {
				requests.Add(1)
				return unavailableWithRetryAfter(req, "30000")
			})
			var err error
			session, err = client.Basin("my-basin").Stream("s").ReadSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if session.Next() {
				t.Fatal("unexpected record")
			}
			var closedErr *SessionClosedError
			if !errors.As(session.Err(), &closedErr) {
				t.Fatalf("got %v, want *SessionClosedError", session.Err())
			}
			if !sawOpen || requests.Load() != 1 {
				t.Fatalf("sawOpen=%v requests=%d, want true, 1", sawOpen, requests.Load())
			}
		})

		t.Run("producer abort and state", func(t *testing.T) {
			var requests atomic.Int32
			prodCtx, prodCancel := context.WithCancel(ctx)
			defer prodCancel()
			var producer *Producer
			var observed ProducerState
			client := newRetryClient(t, RetryConfig{
				MaxAttempts: new(3),
				OnRetry: func(RetryEvent) {
					observed = producer.State()
					prodCancel()
				},
			}, func(_ int, req *http.Request) *http.Response {
				requests.Add(1)
				return unavailableWithRetryAfter(req, "30000")
			})
			var err error
			producer, err = client.Basin("my-basin").Stream("s").Producer(prodCtx, &ProducerOptions{Linger: new(time.Duration(0))})
			if err != nil {
				t.Fatal(err)
			}
			defer producer.Close()
			ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("x")})
			if err != nil {
				t.Fatal(err)
			}
			err = producer.Flush(ctx)
			var aborted *AbortedError
			if !errors.As(err, &aborted) {
				t.Fatalf("Flush: got %v, want *AbortedError", err)
			}
			if _, err := ticket.Ack(ctx); err == nil {
				t.Fatal("expected ticket to fail on abort")
			}
			_ = producer.Close()
			if observed.Status != AppendSessionStatusOpen || observed.UnackedRecords != 1 || requests.Load() != 1 {
				t.Fatalf("observed=%+v requests=%d, want open with 1 unacked and 1 request", observed, requests.Load())
			}
		})
	})

	t.Run("concurrent calls", func(t *testing.T) {
		var events retryEvents
		var server sync.WaitGroup
		t.Cleanup(server.Wait)
		var mu sync.Mutex
		seen := make(map[string]int)
		ackPayload, err := proto.Marshal(&pb.AppendAck{
			Start: &pb.StreamPosition{SeqNum: 0},
			End:   &pb.StreamPosition{SeqNum: 1},
			Tail:  &pb.StreamPosition{SeqNum: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: events.record}, func(_ int, req *http.Request) *http.Response {
			key := req.Method + " " + req.URL.Path + " " + req.Header.Get("Content-Type")
			mu.Lock()
			seen[key]++
			n := seen[key]
			mu.Unlock()
			if n == 1 {
				return unavailable(req)
			}
			switch {
			case strings.HasSuffix(req.URL.Path, "/tail"):
				resp := jsonResponse(http.StatusOK, "", `{"tail":{"seq_num":1,"timestamp":1}}`)
				resp.Request = req
				return resp
			case req.Method == http.MethodGet:
				frame := internalframing.CreateFrame(readBatch, false, internalframing.CompressionNone)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(frame)), Request: req}
			case strings.HasPrefix(req.Header.Get("Content-Type"), "s2s/"):
				body, writer := io.Pipe()
				server.Go(func() {
					if ackThen(t, 0, nil)(internalframing.NewFrameReader(req.Body), writer) {
						_ = writer.Close()
					}
					_, _ = io.Copy(io.Discard, req.Body)
					<-req.Context().Done()
					_ = writer.CloseWithError(req.Context().Err())
				})
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
			default:
				header := http.Header{"Content-Type": {"application/protobuf"}}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(ackPayload)), Request: req}
			}
		})

		stream := client.Basin("my-basin").Stream("s")
		errs := make(chan error, 4)
		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := stream.CheckTail(ctx)
			errs <- err
		})
		wg.Go(func() {
			_, err := stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			errs <- err
		})
		wg.Go(func() {
			session, err := stream.ReadSession(ctx, nil)
			if err != nil {
				errs <- err
				return
			}
			defer session.Close()
			if !session.Next() {
				errs <- session.Err()
				return
			}
			errs <- nil
		})
		wg.Go(func() {
			errs <- produceOne(ctx, stream)
		})
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent call failed: %v", err)
			}
		}

		got := events.get()
		var ops []string
		for _, ev := range got {
			var serverErr *ServerError
			if ev.Basin != testRetryBasin || ev.Stream != "s" || ev.Attempt != 1 || ev.MaxAttempts != 2 || ev.Delay != 0 ||
				!errors.As(ev.Err, &serverErr) || serverErr.Status != http.StatusServiceUnavailable ||
				serverErr.call.op.operation != ev.Operation {
				t.Fatalf("unexpected event: %+v", ev)
			}
			ops = append(ops, ev.Operation)
		}
		slices.Sort(ops)
		want := []string{"append", "check_tail", "producer", "read_session"}
		if !slices.Equal(ops, want) {
			t.Fatalf("got operations %v, want %v", ops, want)
		}
	})
}

func produceOne(ctx context.Context, stream *StreamClient) error {
	producer, err := stream.Producer(ctx, nil)
	if err != nil {
		return err
	}
	defer producer.Close()
	ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("x")})
	if err != nil {
		return err
	}
	_, err = ticket.Ack(ctx)
	return err
}

// appendScript answers one append session request: it reads batch frames
// from requests and writes response frames to w, and reports whether the
// response ends there.
type appendScript func(requests *internalframing.FrameReader, w io.Writer) bool

// ackFrame acks one batch starting at seqNum.
func ackFrame(t *testing.T, seqNum uint64) []byte {
	ack, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: seqNum},
		End:   &pb.StreamPosition{SeqNum: seqNum + 1},
		Tail:  &pb.StreamPosition{SeqNum: seqNum + 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return internalframing.CreateFrame(ack, false, internalframing.CompressionNone)
}

// ackThen acks one batch as starting at seqNum, then writes then, which ends
// the response if set.
func ackThen(t *testing.T, seqNum uint64, then []byte) appendScript {
	ack := ackFrame(t, seqNum)
	return func(requests *internalframing.FrameReader, w io.Writer) bool {
		if _, err := requests.ReadFrame(); err != nil {
			return true
		}
		_, _ = w.Write(append(ack, then...))
		return then != nil
	}
}

// drainAfterAck acks the first batch, then ends with server_draining once
// the second arrives, leaving it unacked.
func drainAfterAck(t *testing.T) appendScript {
	ack := ackFrame(t, 0)
	return func(requests *internalframing.FrameReader, w io.Writer) bool {
		if _, err := requests.ReadFrame(); err != nil {
			return true
		}
		_, _ = w.Write(ack)
		if _, err := requests.ReadFrame(); err != nil {
			return true
		}
		_, _ = w.Write(terminalFrame("server_draining"))
		return true
	}
}

// terminalFrame is a session's terminal 503 frame with the given code.
func terminalFrame(code string) []byte {
	return internalframing.CreateFrameWithStatus([]byte(`{"code":"`+code+`","message":"m"}`), true, internalframing.CompressionNone, http.StatusServiceUnavailable)
}

// appendTwo submits two batches on one append session, then waits for both
// acks.
func appendTwo(ctx context.Context, stream *StreamClient) error {
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		return err
	}
	defer session.Close()
	tickets := make([]*Ticket, 0, 2)
	for range 2 {
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			return err
		}
		tickets = append(tickets, ticket)
	}
	for i, ticket := range tickets {
		if ack, err := ticket.Ack(ctx); err != nil || ack.Start.SeqNum != uint64(i) {
			return fmt.Errorf("batch %d: got %v, %w", i, ack, err)
		}
	}
	return session.Close()
}
