package s2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// pipelineStream serves append sessions over HTTP/2 like a stream does: it
// appends batches in order, checks match_seq_num, and acks each batch.
type pipelineStream struct {
	// drainAfter, if positive, ends the first request with server_draining
	// once it has acked that many batches.
	drainAfter int

	mu       sync.Mutex
	bodies   []string
	attempts []string
}

func (s *pipelineStream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.attempts = append(s.attempts, r.Header.Get("s2-attempt"))
	first := len(s.attempts) == 1
	s.mu.Unlock()
	flusher := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	_ = flusher.Flush()
	terminal := func(status int, body string) {
		_, _ = w.Write(framing.CreateFrameWithStatus([]byte(body), true, framing.CompressionNone, status))
	}
	frames := framing.NewFrameReader(r.Body)
	for acked := 0; ; acked++ {
		frame, err := frames.ReadFrame()
		if err != nil {
			return
		}
		payload, err := frame.DecompressedBody()
		if err != nil {
			return
		}
		input := &pb.AppendInput{}
		if proto.Unmarshal(payload, input) != nil {
			return
		}
		if first && s.drainAfter > 0 && acked == s.drainAfter {
			terminal(http.StatusServiceUnavailable, `{"code":"server_draining","message":"draining"}`)
			return
		}
		s.mu.Lock()
		tail := uint64(len(s.bodies))
		if input.MatchSeqNum != nil && *input.MatchSeqNum != tail {
			s.mu.Unlock()
			terminal(http.StatusPreconditionFailed, fmt.Sprintf(`{"seq_num_mismatch":%d}`, tail))
			return
		}
		for _, record := range input.Records {
			s.bodies = append(s.bodies, string(record.Body[:8]))
		}
		end := uint64(len(s.bodies))
		s.mu.Unlock()
		ack, err := proto.Marshal(&pb.AppendAck{
			Start: &pb.StreamPosition{SeqNum: tail},
			End:   &pb.StreamPosition{SeqNum: end},
			Tail:  &pb.StreamPosition{SeqNum: end},
		})
		if err != nil {
			return
		}
		_, _ = w.Write(framing.CreateFrame(ack, false, framing.CompressionNone))
		_ = flusher.Flush()
	}
}

// pipelineBody is a 4 KiB record body that starts with the batch's index, so
// a pipeline of them outruns the server's reads.
func pipelineBody(i int) []byte {
	body := make([]byte, 4096)
	copy(body, fmt.Sprintf("r%07d", i))
	return body
}

type pipelineResult struct {
	acks      []*AppendAck
	ackErrs   []error
	closeErr  error
	attempts  []string
	committed []string
}

// runPipeline appends count one-record batches through a session without
// waiting for acks. matchSeqNum, if set, gives the batch at an index its
// match_seq_num.
func runPipeline(t *testing.T, server *pipelineStream, policy AppendRetryPolicy, count int, matchSeqNum func(i int) *uint64) pipelineResult {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	httpServer := &http.Server{Handler: server, Protocols: protocols, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = httpServer.Serve(listener) }()
	defer httpServer.Close()
	url := "http://" + listener.Addr().String()

	client := newTestClient(t, &ClientOptions{
		Endpoints:   &Endpoints{Account: url, Basin: url},
		RetryConfig: &RetryConfig{MaxAttempts: 3, AppendRetryPolicy: policy},
	})
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := client.Basin("my-basin").Stream("s").AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Canceled before Close, so a failed check never leaves Close waiting.
	defer session.Close()
	defer cancel()

	tickets := make([]*Ticket, 0, count)
	for i := range count {
		input := &AppendInput{Records: []AppendRecord{{Body: pipelineBody(i)}}}
		if matchSeqNum != nil {
			input.MatchSeqNum = matchSeqNum(i)
		}
		ticket, err := session.Submit(ctx, input)
		if err != nil {
			break
		}
		tickets = append(tickets, ticket)
	}
	result := pipelineResult{acks: make([]*AppendAck, len(tickets)), ackErrs: make([]error, len(tickets))}
	for i, ticket := range tickets {
		result.acks[i], result.ackErrs[i] = ticket.Ack(ctx)
	}
	result.closeErr = session.Close()
	server.mu.Lock()
	defer server.mu.Unlock()
	result.attempts = append(result.attempts, server.attempts...)
	result.committed = append(result.committed, server.bodies...)
	return result
}

// A server error that ends the response mid-pipeline is the session's
// failure, even though ending the response also breaks the request the
// session is still writing.
//
// spec: r1 A6a, T9, T10
func TestAppendSessionServerErrorMidPipelineIsTheSessionFailure(t *testing.T) {
	const count, rejected = 300, 60
	for _, policy := range []AppendRetryPolicy{AppendRetryPolicyAll, AppendRetryPolicyNoSideEffects} {
		t.Run(string(policy), func(t *testing.T) {
			for range 10 {
				result := runPipeline(t, &pipelineStream{}, policy, count, func(i int) *uint64 {
					if i == rejected {
						return Uint64(999_999)
					}
					return Uint64(uint64(i))
				})
				if len(result.attempts) != 1 {
					t.Fatalf("sent %d requests, want 1", len(result.attempts))
				}
				for i := range rejected {
					if result.ackErrs[i] != nil {
						t.Fatalf("batch %d was acked by the server but failed: %v", i, result.ackErrs[i])
					}
				}
				var mismatch *SeqNumMismatchError
				for name, err := range map[string]error{"the rejected batch": result.ackErrs[rejected], "Close": result.closeErr} {
					if !errors.As(err, &mismatch) || errors.As(err, new(*IndefiniteAppendError)) {
						t.Fatalf("%s failed with %T (%v), want the server's SeqNumMismatchError", name, err, err)
					}
				}
			}
		})
	}
}

// A drain that ends the response mid-pipeline hands over to a new request
// without using the retry budget, and every batch is appended once.
//
// spec: r1 T6b, T10
func TestAppendSessionDrainMidPipelineHandsOverForFree(t *testing.T) {
	const count = 300
	for _, tc := range []struct {
		name        string
		policy      AppendRetryPolicy
		matchSeqNum func(i int) *uint64
	}{
		{"all", AppendRetryPolicyAll, nil},
		{"no side effects", AppendRetryPolicyNoSideEffects, func(i int) *uint64 { return Uint64(uint64(i)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				result := runPipeline(t, &pipelineStream{drainAfter: 60}, tc.policy, count, tc.matchSeqNum)
				if result.closeErr != nil {
					t.Fatalf("session failed: %v", result.closeErr)
				}
				if len(result.attempts) != 2 || result.attempts[1] != "1" {
					t.Fatalf("s2-attempt per request: got %v, want [1 1]", result.attempts)
				}
				if len(result.committed) != count {
					t.Fatalf("server appended %d records, want %d", len(result.committed), count)
				}
				for i, ack := range result.acks {
					if err := result.ackErrs[i]; err != nil {
						t.Fatalf("batch %d failed: %v", i, err)
					}
					if want := string(pipelineBody(i)[:8]); ack.Start.SeqNum != uint64(i) || result.committed[i] != want {
						t.Fatalf("batch %d: ack starts at %d and the server has %q there, want %d and %q",
							i, ack.Start.SeqNum, result.committed[i], i, want)
					}
				}
			}
		})
	}
}

// ackThenFailWriter accepts the first write. On the second it delivers the
// first batch's ack and the server's terminal error, as the response reader
// does, and then fails the write.
type ackThenFailWriter struct {
	writes    atomic.Int32
	transport atomic.Pointer[transportAppendSession]
	terminal  error
}

func (w *ackThenFailWriter) Write(p []byte) (int, error) {
	if w.writes.Add(1) == 1 {
		return len(p), nil
	}
	transport := w.transport.Load()
	transport.acksCh <- &AppendAck{End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}
	transport.reportError(w.terminal)
	transport.Close()
	return 0, io.ErrClosedPipe
}

func (w *ackThenFailWriter) Close() error { return nil }

// An ack that arrived before the request broke settles its batch, and the
// server's error goes to the batch it rejected.
//
// spec: r1 A1, T10
func TestAppendSessionAckBeforeFailedWriteSettlesItsBatch(t *testing.T) {
	for range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		retryConfig := &RetryConfig{MaxAttempts: 1}
		stream := newTestStreamClientForAppend(retryConfig)
		writer := &ackThenFailWriter{terminal: decodeAPIError(http.StatusPreconditionFailed, []byte(`{"fencing_token_mismatch":"other"}`))}
		firstWrite := make(chan struct{}, 1)
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			transport := newTransportSession(stream, &notifyingWriter{WriteCloser: writer, wrote: firstWrite})
			writer.transport.Store(transport)
			return transport, nil
		}
		session, err := stream.AppendSession(ctx, &AppendSessionOptions{RetryConfig: retryConfig})
		if err != nil {
			t.Fatal(err)
		}
		input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
		first, err := session.Submit(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-firstWrite:
		case <-ctx.Done():
			t.Fatal("first batch was not sent")
		}
		second, err := session.Submit(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.Ack(ctx); err != nil {
			t.Fatalf("acked batch failed: %v", err)
		}
		var mismatch *FencingTokenMismatchError
		if _, err := second.Ack(ctx); !errors.As(err, &mismatch) {
			t.Fatalf("rejected batch failed with %T (%v), want FencingTokenMismatchError", err, err)
		}
		cancel()
		_ = session.Close()
	}
}

// notifyingWriter signals wrote after each write.
type notifyingWriter struct {
	io.WriteCloser
	wrote chan struct{}
}

func (w *notifyingWriter) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	select {
	case w.wrote <- struct{}{}:
	default:
	}
	return n, err
}
