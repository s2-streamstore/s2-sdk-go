package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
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

const testRetryBasin = BasinName("my-basin")

type retryEvents struct {
	mu     sync.Mutex
	events []RetryEvent
}

func (r *retryEvents) record(event RetryEvent) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *retryEvents) get() []RetryEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RetryEvent(nil), r.events...)
}

func expectRetryEvent(t *testing.T, ev RetryEvent, op string, basin BasinName, stream StreamName, attempt, maxAttempts int) {
	t.Helper()
	var serverErr *ServerError
	if ev.Operation != op || ev.Basin != basin || ev.Stream != stream ||
		ev.Attempt != attempt || ev.MaxAttempts != maxAttempts ||
		!errors.As(ev.Err, &serverErr) || serverErr.Status != http.StatusServiceUnavailable ||
		serverErr.call.op.operation != op {
		t.Fatalf("got %+v, want %s (%q/%q) attempt %d of %d with labeled 503",
			ev, op, basin, stream, attempt, maxAttempts)
	}
}

func expectEvents(t *testing.T, got []RetryEvent, op string, maxAttempts int, attempts ...int) {
	t.Helper()
	if len(got) != len(attempts) {
		t.Fatalf("got %d events %+v, want attempts %v", len(got), got, attempts)
	}
	for i, ev := range got {
		expectRetryEvent(t, ev, op, testRetryBasin, "s", attempts[i], maxAttempts)
		if ev.Delay != 0 {
			t.Fatalf("event %d: got delay %v, want 0", i, ev.Delay)
		}
	}
}

func unavailable(req *http.Request, retryAfterMs ...string) *http.Response {
	resp := jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`)
	resp.Request = req
	if len(retryAfterMs) > 0 {
		resp.Header.Set("retry-after-ms", retryAfterMs[0])
	}
	return resp
}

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

func readBatchBody(t *testing.T, seqNum, tailSeq uint64) []byte {
	t.Helper()
	batch, err := proto.Marshal(&pb.ReadBatch{
		Records: []*pb.SequencedRecord{{SeqNum: seqNum, Body: []byte("x")}},
		Tail:    &pb.StreamPosition{SeqNum: tailSeq},
	})
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func readFrame(t *testing.T, seqNum, tailSeq uint64, advised bool) []byte {
	t.Helper()
	frame := internalframing.CreateFrame(readBatchBody(t, seqNum, tailSeq), false, internalframing.CompressionNone)
	if advised {
		frame[3] |= 0x10 // s2s reconnect-advised flag
	}
	return frame
}

func s2sResponse(req *http.Request, body []byte) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: req}
}

func terminalFrame(code string) []byte {
	return internalframing.CreateFrameWithStatus([]byte(`{"code":"`+code+`","message":"m"}`), true, internalframing.CompressionNone, http.StatusServiceUnavailable)
}

type appendScript func(requests *internalframing.FrameReader, w io.Writer) bool

func serveAppendScript(wg *sync.WaitGroup, req *http.Request, script appendScript) *http.Response {
	body, writer := io.Pipe()
	wg.Go(func() {
		if script(internalframing.NewFrameReader(req.Body), writer) {
			_ = writer.Close()
		}
		_, _ = io.Copy(io.Discard, req.Body)
		<-req.Context().Done()
		_ = writer.CloseWithError(req.Context().Err())
	})
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
}

func ackFrame(t *testing.T, seqNum uint64) []byte {
	t.Helper()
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

func ackThen(t *testing.T, seqNum uint64, then []byte) appendScript {
	t.Helper()
	ack := ackFrame(t, seqNum)
	return func(requests *internalframing.FrameReader, w io.Writer) bool {
		if _, err := requests.ReadFrame(); err != nil {
			return true
		}
		_, _ = w.Write(append(ack, then...))
		return then != nil
	}
}

func drainAfterAck(t *testing.T) appendScript {
	t.Helper()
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

// spec: r1 T11
func TestOnRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("unary", func(t *testing.T) {
		var events retryEvents
		batchBody := readBatchBody(t, 0, 1)
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
			switch attempt {
			case 1:
				return unavailable(req, "15")
			case 2:
				resp := jsonResponse(http.StatusOK, "", `{"basins":[],"has_more":false}`)
				resp.Request = req
				return resp
			case 3, 4, 5, 7, 8, 9, 10:
				return unavailable(req)
			case 6:
				resp := jsonResponse(http.StatusNotFound, "", `{"code":"stream_not_found","message":"missing"}`)
				resp.Request = req
				return resp
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/protobuf"}},
					Body:       io.NopCloser(bytes.NewReader(batchBody)),
					Request:    req,
				}
			}
		})

		if _, err := client.Basins.List(ctx, nil); err != nil {
			t.Fatalf("ListBasins: %v", err)
		}
		if _, err := client.Basin(string(testRetryBasin)).Streams.List(ctx, nil); err == nil {
			t.Fatal("expected ListStreams to fail")
		}
		stream := client.Basin(string(testRetryBasin)).Stream("s")
		if _, err := stream.CheckTail(ctx); err == nil {
			t.Fatal("expected CheckTail 404 to fail")
		}
		if gotBatch, err := stream.Read(ctx, &ReadOptions{RetryPolicy: ReadRetryPolicyUnbounded}); err != nil || len(gotBatch.Records) != 1 {
			t.Fatalf("unbounded Read: got %v, %v, want 1 record", gotBatch, err)
		}

		got := events.get()
		if len(got) != 7 {
			t.Fatalf("got %d events %+v, want 7", len(got), got)
		}
		expectRetryEvent(t, got[0], "list_basins", "", "", 1, 3)
		if got[0].Delay != 15*time.Millisecond || !got[0].Err.HasNoSideEffects() {
			t.Fatalf("event 0: delay=%v noSideEffects=%v, want 15ms, true", got[0].Delay, got[0].Err.HasNoSideEffects())
		}
		expectRetryEvent(t, got[1], "list_streams", testRetryBasin, "", 1, 3)
		expectRetryEvent(t, got[2], "list_streams", testRetryBasin, "", 2, 3)
		expectEvents(t, got[3:], "read", 0, 1, 2, 3, 4)
	})

	t.Run("before_backoff", func(t *testing.T) {
		cases := []struct {
			operation string
			call      func(*StreamClient)
		}{
			{"check_tail", func(s *StreamClient) { _, _ = s.CheckTail(ctx) }},
			{"append", func(s *StreamClient) {
				_, _ = s.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			}},
			{"read_session", func(s *StreamClient) {
				session, err := s.ReadSession(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				if session.Next() {
					t.Fatal("unexpected record")
				}
			}},
			{"append_session", func(s *StreamClient) {
				if err := appendOne(ctx, s); err == nil {
					t.Fatal("expected append session to fail")
				}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.operation, func(t *testing.T) {
				const backoff = 20 * time.Millisecond
				var mu sync.Mutex
				var events []RetryEvent
				var calledAt, retriedAt time.Time
				client := newRetryClient(t, RetryConfig{
					MaxAttempts:  new(2),
					MinBaseDelay: new(backoff),
					MaxBaseDelay: new(backoff),
					OnRetry: func(e RetryEvent) {
						mu.Lock()
						calledAt = time.Now()
						events = append(events, e)
						mu.Unlock()
					},
				}, func(attempt int, req *http.Request) *http.Response {
					if attempt == 2 {
						mu.Lock()
						retriedAt = time.Now()
						mu.Unlock()
					}
					return unavailable(req)
				})
				tc.call(client.Basin(string(testRetryBasin)).Stream("s"))

				mu.Lock()
				got, elapsed, zero := append([]RetryEvent(nil), events...), retriedAt.Sub(calledAt), calledAt.IsZero()
				mu.Unlock()
				if len(got) != 1 {
					t.Fatalf("got %d events %+v, want 1", len(got), got)
				}
				expectRetryEvent(t, got[0], tc.operation, testRetryBasin, "s", 1, 2)
				if got[0].Delay < backoff || got[0].Delay > 2*backoff {
					t.Fatalf("got delay %v, want [%v, %v]", got[0].Delay, backoff, 2*backoff)
				}
				if zero || elapsed < got[0].Delay {
					t.Fatalf("retried %v after OnRetry, want at least %v", elapsed, got[0].Delay)
				}
			})
		}
	})

	t.Run("derived_handles", func(t *testing.T) {
		var parent, own retryEvents
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: parent.record}, func(_ int, req *http.Request) *http.Response {
			return unavailable(req)
		})
		inherits, err := client.Basin(string(testRetryBasin)).Stream("s").WithRetryConfig(&RetryConfig{MaxAttempts: new(3)})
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
		if len(parent.get()) != 2 {
			t.Fatalf("parent OnRetry ran %d times, want 2", len(parent.get()))
		}
	})

	t.Run("panic", func(t *testing.T) {
		const secret = "super-secret-panic-payload"
		var logBuf bytes.Buffer
		calls := 0
		client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: func(RetryEvent) {
			calls++
			panic(secret)
		}}, func(attempt int, req *http.Request) *http.Response {
			if attempt < 3 {
				return unavailable(req)
			}
			resp := jsonResponse(http.StatusOK, "", `{"tail":{"seq_num":42,"timestamp":7}}`)
			resp.Request = req
			return resp
		})
		client.logger = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		tail, err := client.Basin(string(testRetryBasin)).Stream("s").CheckTail(ctx)
		if err != nil || tail.SeqNum != 42 || calls != 2 {
			t.Fatalf("got %v, %v after %d calls, want tail 42 after 2", tail, err, calls)
		}
		logged := logBuf.String()
		if strings.Contains(logged, secret) || strings.Contains(logged, "panic=") {
			t.Fatalf("panic payload leaked into log: %s", logged)
		}
		for _, want := range []string{`msg="s2 OnRetry panicked"`, "operation=check_tail", "attempt=1", "attempt=2"} {
			if !strings.Contains(logged, want) {
				t.Fatalf("log missing %q: %s", want, logged)
			}
		}
	})

	t.Run("json_marshal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  RetryConfig
			want int
		}{
			{"nil_callback", RetryConfig{}, 0},
			{"non_nil_callback", RetryConfig{MaxAttempts: new(5), OnRetry: func(RetryEvent) {}}, 5},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data, err := json.Marshal(tc.cfg)
				if err != nil {
					t.Fatalf("json.Marshal: %v", err)
				}
				var decoded RetryConfig
				if err := json.Unmarshal(data, &decoded); err != nil {
					t.Fatalf("json.Unmarshal: %v", err)
				}
				if decoded.OnRetry != nil {
					t.Fatal("expected OnRetry to stay nil after JSON round-trip")
				}
				got := 0
				if decoded.MaxAttempts != nil {
					got = *decoded.MaxAttempts
				}
				if got != tc.want {
					t.Fatalf("got MaxAttempts=%d, want %d", got, tc.want)
				}
			})
		}
	})

	t.Run("read_sessions", func(t *testing.T) {
		t.Run("unbounded_batch", func(t *testing.T) {
			var events retryEvents
			frame := readFrame(t, 0, 1, false)
			client := newRetryClient(t, RetryConfig{MaxAttempts: new(1), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
				if attempt < 3 {
					return unavailable(req)
				}
				return s2sResponse(req, frame)
			})
			session, err := client.Basin(string(testRetryBasin)).Stream("s").ReadBatchSession(ctx, &ReadOptions{RetryPolicy: ReadRetryPolicyUnbounded})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if !session.Next() {
				t.Fatalf("Next: %v", session.Err())
			}
			expectEvents(t, events.get(), "read_batch_session", 0, 1, 2)
		})

		t.Run("handovers_and_progress", func(t *testing.T) {
			var events retryEvents
			client := newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
				switch attempt {
				case 1:
					return unavailable(req)
				case 2:
					// Progress resets the retry budget (spec T5a).
					return s2sResponse(req, append(readFrame(t, 0, 100, false), terminalFrame("unavailable")...))
				case 3:
					// Reconnect advice is a planned handover, not a retry (spec T6a).
					return s2sResponse(req, readFrame(t, 1, 100, true))
				case 4:
					// Draining after progress is a planned handover, not a retry (spec T6).
					return s2sResponse(req, append(readFrame(t, 2, 100, false), terminalFrame("server_draining")...))
				case 5:
					// Draining without prior progress counts as a retry (spec T6).
					return s2sResponse(req, terminalFrame("server_draining"))
				default:
					return s2sResponse(req, readFrame(t, 3, 100, false))
				}
			})
			session, err := client.Basin(string(testRetryBasin)).Stream("s").ReadSession(ctx, nil)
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
	})

	t.Run("append_sessions", func(t *testing.T) {
		cases := []struct {
			name     string
			scripts  []appendScript
			run      func(context.Context, *StreamClient) error
			attempts []int
		}{
			{"retry", []appendScript{nil, ackThen(t, 0, nil)}, appendOne, []int{1}},
			// Draining after progress is a planned handover, not a retry (spec T6).
			{"drain_after_progress", []appendScript{drainAfterAck(t), ackThen(t, 1, nil)}, appendTwo, nil},
			// An idle request ending with nothing unacked isn't retried (spec T9).
			{"idle_ending", []appendScript{ackThen(t, 0, terminalFrame("unavailable"))}, appendOne, nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var events retryEvents
				var server sync.WaitGroup
				t.Cleanup(server.Wait)
				client := newRetryClient(t, RetryConfig{MaxAttempts: new(2), OnRetry: events.record}, func(attempt int, req *http.Request) *http.Response {
					if attempt > len(tc.scripts) || tc.scripts[attempt-1] == nil {
						return unavailable(req)
					}
					return serveAppendScript(&server, req, tc.scripts[attempt-1])
				})
				if err := tc.run(ctx, client.Basin(string(testRetryBasin)).Stream("s")); err != nil {
					t.Fatal(err)
				}
				expectEvents(t, events.get(), "append_session", 2, tc.attempts...)
			})
		}

		t.Run("draining_close", func(t *testing.T) {
			var events retryEvents
			var server sync.WaitGroup
			t.Cleanup(server.Wait)
			firstArrived, releaseFirst := make(chan struct{}), make(chan struct{})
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
				return serveAppendScript(&server, req, ackThen(t, 0, nil))
			})
			producer, err := client.Basin(string(testRetryBasin)).Stream("s").Producer(ctx, &ProducerOptions{Linger: new(time.Duration(0))})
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
			for producer.State().Status != AppendSessionStatusClosing {
				if ctx.Err() != nil {
					t.Fatal("producer never entered closing state")
				}
				runtime.Gosched()
			}
			release()
			if err := <-closeErrCh; err != nil {
				t.Fatalf("Close: %v", err)
			}
			if ack, err := ticket.Ack(ctx); err != nil || ack.SeqNum != 0 {
				t.Fatalf("Ack: got %v, %v, want seq 0", ack, err)
			}
			expectEvents(t, events.get(), "producer", 2, 1)
		})
	})

	t.Run("in_callback", func(t *testing.T) {
		slowRetryClient := func(t *testing.T, onRetry func(RetryEvent)) (*Client, *atomic.Int32) {
			t.Helper()
			var requests atomic.Int32
			return newRetryClient(t, RetryConfig{MaxAttempts: new(3), OnRetry: onRetry}, func(_ int, req *http.Request) *http.Response {
				requests.Add(1)
				return unavailable(req, "30000")
			}), &requests
		}

		t.Run("client_close", func(t *testing.T) {
			var client *Client
			var requests *atomic.Int32
			client, requests = slowRetryClient(t, func(RetryEvent) { _ = client.Close() })
			_, err := client.Basin(string(testRetryBasin)).Stream("s").CheckTail(ctx)
			var aborted *AbortedError
			if !errors.As(err, &aborted) || requests.Load() != 1 {
				t.Fatalf("got err=%v requests=%d, want *AbortedError, 1", err, requests.Load())
			}
		})

		t.Run("read_close", func(t *testing.T) {
			var session *ReadSession
			var sawOpen bool
			client, requests := slowRetryClient(t, func(RetryEvent) {
				sawOpen = session.IsOpen()
				_ = session.Close()
			})
			var err error
			if session, err = client.Basin(string(testRetryBasin)).Stream("s").ReadSession(ctx, nil); err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if session.Next() {
				t.Fatal("unexpected record")
			}
			var closedErr *SessionClosedError
			if !errors.As(session.Err(), &closedErr) || !sawOpen || requests.Load() != 1 {
				t.Fatalf("err=%v sawOpen=%v requests=%d, want *SessionClosedError, true, 1", session.Err(), sawOpen, requests.Load())
			}
		})

		t.Run("producer_abort", func(t *testing.T) {
			prodCtx, prodCancel := context.WithCancel(ctx)
			defer prodCancel()
			var producer *Producer
			var observed ProducerState
			client, requests := slowRetryClient(t, func(RetryEvent) {
				observed = producer.State()
				prodCancel()
			})
			var err error
			if producer, err = client.Basin(string(testRetryBasin)).Stream("s").Producer(prodCtx, &ProducerOptions{Linger: new(time.Duration(0))}); err != nil {
				t.Fatal(err)
			}
			defer producer.Close()
			ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("x")})
			if err != nil {
				t.Fatal(err)
			}
			var aborted *AbortedError
			if err := producer.Flush(ctx); !errors.As(err, &aborted) {
				t.Fatalf("Flush: got %v, want *AbortedError", err)
			}
			if _, err := ticket.Ack(ctx); err == nil {
				t.Fatal("expected ticket to fail on abort")
			}
			_ = producer.Close()
			if observed.Status != AppendSessionStatusOpen || observed.UnackedRecords != 1 || requests.Load() != 1 {
				t.Fatalf("observed=%+v requests=%d, want open with 1 unacked, 1 request", observed, requests.Load())
			}
		})
	})

	t.Run("concurrent", func(t *testing.T) {
		var events retryEvents
		var server sync.WaitGroup
		t.Cleanup(server.Wait)
		var mu sync.Mutex
		seen := make(map[string]int)
		frame, ackBody := readFrame(t, 0, 1, false), oneRecordAckBody(t)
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
				return s2sResponse(req, frame)
			case strings.HasPrefix(req.Header.Get("Content-Type"), "s2s/"):
				return serveAppendScript(&server, req, ackThen(t, 0, nil))
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/protobuf"}},
					Body:       io.NopCloser(bytes.NewReader(ackBody)),
					Request:    req,
				}
			}
		})

		stream := client.Basin(string(testRetryBasin)).Stream("s")
		calls := []func() error{
			func() error { _, err := stream.CheckTail(ctx); return err },
			func() error {
				_, err := stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
				return err
			},
			func() error {
				session, err := stream.ReadSession(ctx, nil)
				if err != nil {
					return err
				}
				defer session.Close()
				if !session.Next() {
					return session.Err()
				}
				return nil
			},
			func() error { return produceOne(ctx, stream) },
		}
		errs := make(chan error, len(calls))
		var wg sync.WaitGroup
		for _, fn := range calls {
			wg.Go(func() { errs <- fn() })
		}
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
			expectRetryEvent(t, ev, ev.Operation, testRetryBasin, "s", 1, 2)
			if ev.Delay != 0 {
				t.Fatalf("unexpected delay %v on %+v", ev.Delay, ev)
			}
			ops = append(ops, ev.Operation)
		}
		slices.Sort(ops)
		if want := []string{"append", "check_tail", "producer", "read_session"}; !slices.Equal(ops, want) {
			t.Fatalf("got operations %v, want %v", ops, want)
		}
	})
}
