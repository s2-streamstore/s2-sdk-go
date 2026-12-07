package s2

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// scriptedAppendServer is a scripted server for append session requests. It records
// when each request arrived and lets the test write acks on the latest one.
type scriptedAppendServer struct {
	t *testing.T
	// reject answers the first request with this response, if set.
	reject func() *http.Response
	// delay is how long each response takes to begin.
	delay time.Duration

	mu       sync.Mutex
	arrived  []time.Time
	contexts []context.Context
	writer   *io.PipeWriter
}

func (s *scriptedAppendServer) RoundTrip(req *http.Request) (*http.Response, error) {
	go func() {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}()
	s.mu.Lock()
	s.arrived = append(s.arrived, time.Now())
	s.contexts = append(s.contexts, req.Context())
	first := len(s.arrived) == 1
	s.mu.Unlock()
	if first && s.reject != nil {
		return s.reject(), nil
	}
	time.Sleep(s.delay)
	body, writer := io.Pipe()
	go func() {
		<-req.Context().Done()
		_ = writer.CloseWithError(req.Context().Err())
	}()
	s.mu.Lock()
	s.writer = writer
	s.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
}

// ack acknowledges the one-record batch at seqNum on the latest request.
func (s *scriptedAppendServer) ack(seqNum uint64, reconnectAdvised bool) {
	s.t.Helper()
	data, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: seqNum},
		End:   &pb.StreamPosition{SeqNum: seqNum + 1},
		Tail:  &pb.StreamPosition{SeqNum: seqNum + 1},
	})
	if err != nil {
		s.t.Fatal(err)
	}
	frame := framing.CreateFrame(data, false, framing.CompressionNone)
	if reconnectAdvised {
		frame[3] |= 0x10
	}
	s.mu.Lock()
	writer := s.writer
	s.mu.Unlock()
	if _, err := writer.Write(frame); err != nil {
		s.t.Fatalf("write ack %d: %v", seqNum, err)
	}
}

func (s *scriptedAppendServer) requests() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.arrived)
}

func newScriptedStreamClient(rt http.RoundTripper) *StreamClient {
	retryConfig := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	basin := &BasinClient{baseURL: "http://example.com/v1", accessToken: "token", retryConfig: retryConfig}
	basin.client = &Client{streamingClient: &http.Client{Transport: rt}}
	return &StreamClient{name: StreamName("test"), basinClient: basin}
}

func rateLimitedResponse() *http.Response {
	resp := jsonResponse(http.StatusTooManyRequests, "", `{"code":"rate_limited","message":"slow down"}`)
	resp.Header.Set("retry-after-ms", "400")
	return resp
}

// A session waits for the server's retry-after-ms before its next request,
// as a unary call does.
//
// spec: r1 T3
func TestSessionsWaitForRetryAfterMs(t *testing.T) {
	const retryAfter = 400 * time.Millisecond
	check := func(t *testing.T, arrived []time.Time) {
		t.Helper()
		if len(arrived) != 2 {
			t.Fatalf("sent %d requests, want 2", len(arrived))
		}
		if gap := arrived[1].Sub(arrived[0]); gap != retryAfter {
			t.Fatalf("retried after %v, want %v", gap, retryAfter)
		}
	}
	t.Run("append session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &scriptedAppendServer{t: t, reject: rateLimitedResponse}
			stream := newScriptedStreamClient(server)
			ctx, cancel := context.WithCancel(context.Background())
			session, err := withRetry(t, stream, stream.basinClient.retryConfig).AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			// Canceled before Close, so a failed check never leaves Close
			// waiting on an unacked batch.
			defer cancel()
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			check(t, server.requests())
			server.ack(0, false)
			if _, err := ticket.Ack(ctx); err != nil {
				t.Fatalf("ack: %v", err)
			}
		})
	})
	t.Run("read session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var arrived []time.Time
			record := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}})
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				arrived = append(arrived, time.Now())
				if len(arrived) == 1 {
					return rateLimitedResponse(), nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(record)), Header: make(http.Header), Request: req}, nil
			})
			session, err := newScriptedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Count: Uint64(1)})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if !session.Next() {
				t.Fatalf("expected a record, got %v", session.Err())
			}
			check(t, arrived)
		})
	})
}

// Reconnect advice declined during the 60 s cooldown is acted on when the
// server repeats it on the same request after the cooldown.
//
// spec: r1 T6a
func TestSessionsActOnReconnectAdviceRepeatedAfterCooldown(t *testing.T) {
	t.Run("append session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &scriptedAppendServer{t: t}
			stream := newScriptedStreamClient(server)
			ctx, cancel := context.WithCancel(context.Background())
			session, err := withRetry(t, stream, stream.basinClient.retryConfig).AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			// Canceled before Close, so a failed check never leaves Close
			// waiting on an unacked batch.
			defer cancel()
			// Each step appends one batch, has the server ack it with
			// reconnect advice, and reports how many requests exist so far.
			step := func(seqNum uint64) int {
				t.Helper()
				ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				requests := len(server.requests())
				server.ack(seqNum, true)
				if _, err := ticket.Ack(ctx); err != nil {
					t.Fatalf("ack %d: %v", seqNum, err)
				}
				synctest.Wait()
				return requests
			}
			if got := step(0); got != 1 {
				t.Fatalf("first batch went out on request %d, want 1", got)
			}
			// The advice on request 1 was taken, so this batch opens request 2.
			// Advice on request 2 comes inside the cooldown and is declined.
			if got := step(1); got != 2 {
				t.Fatalf("batch after the handover went out on request %d, want 2", got)
			}
			time.Sleep(advisedReconnectIdle + time.Second)
			// Still request 2; its repeated advice now comes after the cooldown.
			if got := step(2); got != 2 {
				t.Fatalf("batch after declined advice went out on request %d, want 2", got)
			}
			if got := step(3); got != 3 {
				t.Fatalf("batch after the repeated advice went out on request %d, want 3", got)
			}
		})
	})
	t.Run("read session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			frame := func(seqNum uint64, advised bool) []byte {
				data := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: seqNum}})
				if advised {
					data[3] |= 0x10
				}
				return data
			}
			var starts []string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				starts = append(starts, req.URL.Query().Get("seq_num"))
				var body []byte
				switch len(starts) {
				case 1:
					body = frame(0, true)
				case 2:
					// The first advice comes inside the cooldown.
					body = slices.Concat(frame(1, true), frame(2, true), frame(3, false))
				default:
					body = frame(3, false)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: req}, nil
			})
			session, err := newScriptedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0), Count: Uint64(4)})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			for seqNum := range uint64(4) {
				if seqNum == 2 {
					time.Sleep(advisedReconnectIdle + time.Second)
				}
				if !session.Next() || session.Record().SeqNum != seqNum {
					t.Fatalf("expected record %d, got err %v", seqNum, session.Err())
				}
			}
			if want := []string{"0", "1", "3"}; !slices.Equal(starts, want) {
				t.Fatalf("requests started at %v, want %v", starts, want)
			}
		})
	})
}

// A batch submitted as soon as an advice-carrying ack settles never starts on
// the advised request, and exact-60s cooldown expiry accepts repeated advice.
//
// spec: r1 T6a
func TestAppendSessionReconnectAdviceOrderingAndExactCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &scriptedAppendServer{t: t}
		stream := newScriptedStreamClient(server)
		ctx, cancel := context.WithCancel(context.Background())
		session, err := withRetry(t, stream, stream.basinClient.retryConfig).AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		defer cancel()

		submit := func() *Ticket {
			t.Helper()
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			return ticket
		}

		// Submit batch 0 on request 1 and ack with reconnect advice.
		t0 := submit()
		synctest.Wait()
		server.ack(0, true)
		if _, err := t0.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		// Immediately submit batch 1 without yielding; it must land on request 2
		// because request 1 was half-closed before t0 settled.
		t1 := submit()
		synctest.Wait()
		if got := len(server.requests()); got != 2 {
			t.Fatalf("requests after immediate post-advice submit = %d, want 2", got)
		}
		// Ack batch 1 with advice inside the cooldown (declined).
		server.ack(1, true)
		if _, err := t1.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		// Advance exactly 60s (advisedReconnectIdle): cooldown has elapsed.
		time.Sleep(advisedReconnectIdle)
		t2 := submit()
		synctest.Wait()
		if got := len(server.requests()); got != 2 {
			t.Fatalf("requests after declined advice = %d, want 2", got)
		}
		server.ack(2, true)
		if _, err := t2.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		t3 := submit()
		synctest.Wait()
		if got := len(server.requests()); got != 3 {
			t.Fatalf("requests after exact-60s repeated advice = %d, want 3", got)
		}
		server.ack(3, false)
		if _, err := t3.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	})
}
