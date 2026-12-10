package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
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

// expectEvents checks each event's fields and that its error is the
// failed attempt's 503, labeled with the call.
func expectEvents(t *testing.T, got []RetryEvent, operation string, maxAttempts int, attempts ...int) {
	t.Helper()
	if len(got) != len(attempts) {
		t.Fatalf("got %d events %+v, want attempts %v", len(got), got, attempts)
	}
	for i, event := range got {
		var serverErr *ServerError
		if event.Operation != operation || event.Basin != "my-basin" || event.Stream != "s" ||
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

	t.Run("unary", func(t *testing.T) {
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(_ int, req *http.Request) *http.Response {
			return unavailable(req)
		})
		if _, err := client.Basin("my-basin").Stream("s").CheckTail(ctx); err == nil {
			t.Fatal("expected the call to fail")
		}
		expectEvents(t, events.get(), "check_tail", 3, 1, 2)
	})

	t.Run("before the backoff", func(t *testing.T) {
		const backoff = 50 * time.Millisecond
		var calledAt, retriedAt time.Time
		var event RetryEvent
		client := newRetryClient(t, RetryConfig{
			MaxAttempts:  new(2),
			MinBaseDelay: new(backoff),
			MaxBaseDelay: new(backoff),
			OnRetry: func(e RetryEvent) {
				calledAt, event = time.Now(), e
			},
		}, func(attempt int, req *http.Request) *http.Response {
			if attempt == 2 {
				retriedAt = time.Now()
			}
			return unavailable(req)
		})
		_, _ = client.Basin("my-basin").Stream("s").CheckTail(ctx)
		// The delay is the backoff plus up to as much again in jitter.
		if event.Delay < backoff || event.Delay > 2*backoff {
			t.Fatalf("got delay %v, want %v to %v", event.Delay, backoff, 2*backoff)
		}
		if calledAt.IsZero() || retriedAt.Sub(calledAt) < event.Delay {
			t.Fatalf("retried %v after OnRetry, want at least its delay %v", retriedAt.Sub(calledAt), event.Delay)
		}
	})

	t.Run("unary append", func(t *testing.T) {
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: events.record}, func(_ int, req *http.Request) *http.Response {
			return unavailable(req)
		})
		_, _ = client.Basin("my-basin").Stream("s").Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		expectEvents(t, events.get(), "append", 2, 1)
	})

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
		policy      ReadRetryPolicy
		maxAttempts int
	}{
		{"read session", ReadRetryPolicyBudgeted, 3},
		{"unbounded read session", ReadRetryPolicyUnbounded, 0},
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
			session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, &ReadOptions{RetryPolicy: tc.policy})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if !session.Next() {
				t.Fatalf("Next: %v", session.Err())
			}
			expectEvents(t, events.get(), "read_session", tc.maxAttempts, 1, 2)
		})
	}

	t.Run("read session after progress", func(t *testing.T) {
		record := func(seqNum uint64) []byte {
			batch, err := proto.Marshal(&pb.ReadBatch{
				Records: []*pb.SequencedRecord{{SeqNum: seqNum, Body: []byte("x")}},
				Tail:    &pb.StreamPosition{SeqNum: 100},
			})
			if err != nil {
				t.Fatal(err)
			}
			return internalframing.CreateFrame(batch, false, internalframing.CompressionNone)
		}
		terminal := func(code string) []byte {
			return internalframing.CreateFrameWithStatus([]byte(`{"code":"`+code+`","message":"m"}`), true, internalframing.CompressionNone, http.StatusServiceUnavailable)
		}
		var events retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			var body []byte
			switch attempt {
			case 1:
				return unavailable(req)
			case 2:
				// Progress, then a failure: the budget starts over (spec T5a).
				body = append(record(0), terminal("unavailable")...)
			case 3:
				// A drain after progress is a planned handover, not a retry
				// (spec T6).
				body = append(record(1), terminal("server_draining")...)
			default:
				body = record(2)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: req}
		})
		session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		for want := range uint64(3) {
			if !session.Next() || session.Record().SeqNum != want {
				t.Fatalf("got record %v, %v, want %d", session.Record().SeqNum, session.Err(), want)
			}
		}
		expectEvents(t, events.get(), "read_session", 3, 1, 1)
	})

	ack, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: 0},
		End:   &pb.StreamPosition{SeqNum: 1},
		Tail:  &pb.StreamPosition{SeqNum: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		operation string
		submit    func(context.Context, *StreamClient) error
	}{
		{"append_session", appendOne},
		{"producer", produceOne},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			var events retryEvents
			var server sync.WaitGroup
			t.Cleanup(server.Wait)
			client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
				if attempt == 1 {
					return unavailable(req)
				}
				body, writer := io.Pipe()
				server.Go(func() {
					if _, err := internalframing.NewFrameReader(req.Body).ReadFrame(); err != nil {
						_ = writer.CloseWithError(err)
						return
					}
					_, _ = writer.Write(internalframing.CreateFrame(ack, false, internalframing.CompressionNone))
					_, _ = io.Copy(io.Discard, req.Body)
					<-req.Context().Done()
					_ = writer.CloseWithError(req.Context().Err())
				})
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
			})
			if err := tc.submit(ctx, client.Basin("my-basin").Stream("s")); err != nil {
				t.Fatal(err)
			}
			expectEvents(t, events.get(), tc.operation, 3, 1)
		})
	}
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
