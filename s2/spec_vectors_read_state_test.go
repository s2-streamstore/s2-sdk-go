//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// The reconnect-advised flag bit of a regular s2s frame (s2s.md).
const s2sReconnectAdvised = 0x10

const vectorWaitTimeout = 3 * time.Second

type readStatePosition struct {
	SeqNum    vectorNumber `json:"seq_num"`
	Timestamp vectorNumber `json:"timestamp"`
}

type readStateExpect struct {
	Iteration        json.RawMessage    `json:"iteration"`
	NextSeqNum       *vectorNumber      `json:"next_seq_num"`
	LastObservedTail *readStatePosition `json:"last_observed_tail"`
	IsCaughtUp       bool               `json:"is_caught_up"`
	IsOpen           *bool              `json:"is_open"`
}

type readStateStep struct {
	Op      string `json:"op"`
	Records []struct {
		SeqNum    vectorNumber `json:"seq_num"`
		Timestamp vectorNumber `json:"timestamp"`
		BodyLen   int          `json:"body_len"`
	} `json:"records"`
	Tail             *readStatePosition         `json:"tail"`
	ReconnectAdvised bool                       `json:"reconnect_advised"`
	Status           int                        `json:"status"`
	Code             *string                    `json:"code"`
	Message          *string                    `json:"message"`
	UntilCaughtUp    bool                       `json:"until_caught_up"`
	ExpectRequest    map[string]json.RawMessage `json:"expect_request"`
	Expect           json.RawMessage            `json:"expect"`
}

type readStateVector struct {
	vectorCase
	Start struct {
		SeqNum     *vectorNumber `json:"seq_num"`
		Timestamp  *vectorNumber `json:"timestamp"`
		TailOffset *vectorNumber `json:"tail_offset"`
		Clamp      *bool         `json:"clamp"`
	} `json:"start"`
	Stop *struct {
		Count *vectorNumber `json:"count"`
		Bytes *vectorNumber `json:"bytes"`
		Until *vectorNumber `json:"until"`
		Wait  *vectorNumber `json:"wait"`
	} `json:"stop"`
	Steps []readStateStep `json:"steps"`
}

// spec: r1 D4, R1, R6, R7, R7a, R7b, R7c, R7d, R8, R8a, R8b, R8c, R9, R9a, R9b, R9c, R9d
// spec: r1 R10, R10a, R10b, R10c, T6a, T6b
func TestSpecVectorsReadState(t *testing.T) {
	runVectors(t, "read_state.json", func(t *testing.T, c readStateVector) {
		server := newReadStateServer(c.expectedRequests())
		client := newTestClient(t, &ClientOptions{
			HTTPClient:  &http.Client{Transport: server},
			RetryConfig: &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)},
		})
		client.streamingClient = &http.Client{Transport: server}

		// Canceling the opening context aborts the session (R9d).
		ctx, abort := context.WithCancel(context.Background())
		defer abort()
		session, err := client.Basin("my-basin").Stream("s").ReadSession(ctx, c.readOptions(t))
		if err != nil {
			t.Fatalf("ReadSession: %v", err)
		}

		h := &readStateHarness{t: t, session: session, server: server}
		// Also runs when a step stops the case early.
		defer h.finish()
		for i, step := range c.Steps {
			label := fmt.Sprintf("step %d %s", i, step.Op)
			h.run(label, step, abort)
			h.checkRequests(label)
		}
	})
}

// expectedRequests counts the requests a case allows: the first request once
// the server sends anything, then one per next_request step. A session sends
// no request until iteration pulls (R5), so a case with no server events
// expects none.
func (c readStateVector) expectedRequests() int {
	n, serves := 0, false
	for _, step := range c.Steps {
		switch step.Op {
		case "next_request":
			n++
			serves = true
		case "receive_batch", "receive_heartbeat", "receive_clean_end", "receive_error", opDisconnect:
			serves = true
		}
	}
	if !serves {
		return 0
	}
	return n + 1
}

func (c readStateVector) readOptions(t *testing.T) *ReadOptions {
	t.Helper()
	opts := &ReadOptions{Clamp: c.Start.Clamp}
	switch {
	case c.Start.SeqNum != nil:
		opts.Start = ReadFromSeqNum(c.Start.SeqNum.uint64Value(t))
	case c.Start.Timestamp != nil:
		opts.Start = ReadFromTimestamp(c.Start.Timestamp.uint64Value(t))
	case c.Start.TailOffset != nil:
		opts.Start = ReadFromTailOffset(c.Start.TailOffset.uintValue(t, "tail_offset", 64, true))
	}
	if stop := c.Stop; stop != nil {
		if v := stop.Count; v != nil {
			opts.Count = new(v.uint64Value(t))
		}
		if v := stop.Bytes; v != nil {
			opts.Bytes = new(v.uint64Value(t))
		}
		if v := stop.Until; v != nil {
			opts.Until = new(v.uint64Value(t))
		}
		if v := stop.Wait; v != nil {
			opts.Wait = new(uint32(v.uintValue(t, "wait", 32, true)))
		}
	}
	return opts
}

type pullResult struct {
	ok     bool
	record SequencedRecord
	err    error
}

type readStateHarness struct {
	t       *testing.T
	session *ReadSession
	server  *readStateServer
	// attempt is the index of the request that server events go to.
	attempt int
	// pending holds a pull started by next_request, which the next pull step
	// takes over.
	pending chan pullResult
	// until is the until_caught_up() iterator that consecutive
	// pull_until_caught_up steps share; untilStop releases it.
	until     func() (SequencedRecord, error, bool)
	untilStop func()
	// reported is how many unexpected requests have been reported so far.
	reported int
}

// finish closes the session and waits for any pull in progress to return,
// so the final request check counts every request the session opened.
func (h *readStateHarness) finish() {
	if err := h.session.Close(); err != nil {
		h.t.Errorf("end: Close: %v", err)
	}
	if h.pending != nil {
		select {
		case <-h.pending:
		case <-time.After(vectorWaitTimeout):
			h.t.Errorf("end: pull did not stop after Close")
		}
	}
	h.releaseUntil()
	h.checkRequests("end")
}

// checkRequests reports any request the case doesn't allow that opened since
// the last check.
func (h *readStateHarness) checkRequests(label string) {
	if n := h.server.unexpected(); n > h.reported {
		h.t.Errorf("%s: opened %d unexpected request(s)", label, n-h.reported)
		h.reported = n
	}
}

func (h *readStateHarness) run(label string, step readStateStep, abort context.CancelFunc) {
	t := h.t
	switch step.Op {
	case "check":
		h.checkState(label, step.expect(t))
	case "receive_batch", "receive_heartbeat":
		batch := &pb.ReadBatch{Tail: step.Tail.proto(t)}
		for _, r := range step.Records {
			batch.Records = append(batch.Records, &pb.SequencedRecord{
				SeqNum:    r.SeqNum.uint64Value(t),
				Timestamp: r.Timestamp.uint64Value(t),
				Body:      make([]byte, r.BodyLen),
			})
		}
		data, err := proto.Marshal(batch)
		if err != nil {
			t.Fatalf("%s: marshal: %v", label, err)
		}
		frame := internalframing.CreateFrame(data, false, internalframing.CompressionNone)
		if step.ReconnectAdvised {
			frame[3] |= s2sReconnectAdvised
		}
		h.server.send(h.attempt, serverEvent{frame: frame})
	case "receive_clean_end":
		h.server.send(h.attempt, serverEvent{end: true})
	case opDisconnect:
		h.server.send(h.attempt, serverEvent{disconnect: true})
	case "receive_error":
		h.server.send(h.attempt, serverEvent{status: step.Status, body: step.errorBody(t)})
	case "next_request":
		h.startPull(step.UntilCaughtUp)
		h.attempt++
		query, ok := h.server.awaitRequest(h.attempt)
		if !ok {
			t.Fatalf("%s: request %d never opened", label, h.attempt)
		}
		for key, raw := range step.ExpectRequest {
			if got, want := queryValue(query, key), string(raw); got != want {
				t.Errorf("%s: query %s: got %s, want %s", label, key, got, want)
			}
		}
		if step.Expect != nil {
			h.checkState(label, step.expect(t))
		}
	case "pull", "pull_until_caught_up":
		want := step.expect(t)
		got := h.pull(label, step.Op == "pull_until_caught_up")
		if g, w := got.describe(), describeIteration(t, want.Iteration); g != w {
			t.Errorf("%s: iteration: got %s, want %s", label, g, w)
		}
		h.checkState(label, want)
	case "close":
		if err := h.session.Close(); err != nil {
			t.Errorf("%s: Close: %v", label, err)
		}
		h.checkState(label, step.expect(t))
	case "abort":
		abort()
		h.checkState(label, step.expect(t))
	default:
		t.Fatalf("%s: unknown op", label)
	}
}

func (h *readStateHarness) startPull(untilCaughtUp bool) {
	if h.pending != nil {
		return
	}
	if !untilCaughtUp {
		// A normal pull drops the until_caught_up() iterator first (R8b).
		h.releaseUntil()
	} else if h.until == nil {
		h.until, h.untilStop = iter.Pull2(h.session.UntilCaughtUp())
	}
	result := make(chan pullResult, 1)
	h.pending = result
	next := h.until
	go func() {
		if !untilCaughtUp {
			ok := h.session.Next()
			result <- pullResult{ok: ok, record: h.session.Record(), err: h.session.Err()}
			return
		}
		record, err, ok := next()
		switch {
		case !ok:
			result <- pullResult{}
		case err != nil:
			result <- pullResult{err: err}
		default:
			result <- pullResult{ok: true, record: record}
		}
	}()
}

func (h *readStateHarness) releaseUntil() {
	if h.untilStop != nil {
		h.untilStop()
	}
	h.until, h.untilStop = nil, nil
}

func (h *readStateHarness) pull(label string, untilCaughtUp bool) pullResult {
	h.startPull(untilCaughtUp)
	select {
	case result := <-h.pending:
		h.pending = nil
		if untilCaughtUp && (!result.ok || result.err != nil) {
			// The iterator ended; the next pull_until_caught_up starts a new one.
			h.releaseUntil()
		}
		return result
	case <-time.After(vectorWaitTimeout):
		h.t.Fatalf("%s: pull did not finish", label)
		return pullResult{}
	}
}

func (h *readStateHarness) checkState(label string, want readStateExpect) {
	t := h.t
	t.Helper()
	gotNext := unsetLabel
	if next, ok := h.session.NextSeqNum(); ok {
		gotNext = fmt.Sprint(next)
	}
	wantNext := unsetLabel
	if want.NextSeqNum != nil {
		wantNext = fmt.Sprint(want.NextSeqNum.uint64Value(t))
	}
	if gotNext != wantNext {
		t.Errorf("%s: next_seq_num: got %s, want %s", label, gotNext, wantNext)
	}
	if got, want := fmtPosition(h.session.LastObservedTail()), fmtPosition(want.LastObservedTail.position(t)); got != want {
		t.Errorf("%s: last_observed_tail: got %s, want %s", label, got, want)
	}
	if got := h.session.IsCaughtUp(); got != want.IsCaughtUp {
		t.Errorf("%s: is_caught_up: got %t, want %t", label, got, want.IsCaughtUp)
	}
	if want.IsOpen != nil {
		if got := h.session.IsOpen(); got != *want.IsOpen {
			t.Errorf("%s: is_open: got %t, want %t", label, got, *want.IsOpen)
		}
	}
}

func (r pullResult) describe() string {
	switch {
	case r.ok:
		return fmt.Sprintf("record %d", r.record.SeqNum)
	case r.err == nil:
		return outcomeClean
	default:
		return "error " + errorKind(r.err)
	}
}

func describeIteration(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var clean string
	if json.Unmarshal(raw, &clean) == nil && clean == outcomeClean {
		return outcomeClean
	}
	var outcome struct {
		Record *vectorNumber `json:"record"`
		Error  string        `json:"error"`
	}
	if err := json.Unmarshal(raw, &outcome); err != nil {
		t.Fatalf("unexpected iteration: %s", raw)
	}
	if outcome.Record != nil {
		return fmt.Sprintf("record %d", outcome.Record.uint64Value(t))
	}
	return "error " + outcome.Error
}

// expect takes the if_representable branch, since a uint64 represents every
// value in these cases.
func (s readStateStep) expect(t *testing.T) readStateExpect {
	t.Helper()
	raw := representable(s.Expect)
	var want readStateExpect
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("unexpected expect: %s", s.Expect)
	}
	return want
}

func (s readStateStep) errorBody(t *testing.T) []byte {
	t.Helper()
	var body any
	if s.Status == http.StatusRequestedRangeNotSatisfiable && s.Tail != nil {
		pos := s.Tail.position(t)
		body = map[string]any{"tail": map[string]uint64{"seq_num": pos.SeqNum, "timestamp": pos.Timestamp}}
	} else {
		fields := map[string]string{"message": ""}
		if s.Code != nil {
			fields["code"] = *s.Code
		}
		if s.Message != nil {
			fields["message"] = *s.Message
		}
		body = fields
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal error body: %v", err)
	}
	return data
}

func (p *readStatePosition) position(t *testing.T) *StreamPosition {
	t.Helper()
	if p == nil {
		return nil
	}
	return &StreamPosition{SeqNum: p.SeqNum.uint64Value(t), Timestamp: p.Timestamp.uint64Value(t)}
}

func (p *readStatePosition) proto(t *testing.T) *pb.StreamPosition {
	t.Helper()
	pos := p.position(t)
	if pos == nil {
		return nil
	}
	return &pb.StreamPosition{SeqNum: pos.SeqNum, Timestamp: pos.Timestamp}
}

func fmtPosition(pos *StreamPosition) string {
	if pos == nil {
		return unsetLabel
	}
	return fmt.Sprintf("{%d, %d}", pos.SeqNum, pos.Timestamp)
}

// queryValue renders a query parameter the way expect_request writes it.
func queryValue(query url.Values, key string) string {
	if !query.Has(key) {
		return "null"
	}
	value := query.Get(key)
	if key == "clamp" {
		return value
	}
	return `"` + value + `"`
}

// serverEvent is one scripted server action on a read request.
type serverEvent struct {
	frame      []byte
	end        bool
	disconnect bool
	// status, when set, is an error response, or a terminal message once the
	// response has begun.
	status int
	body   []byte
}

type serverAttempt struct {
	opened chan struct{}
	query  url.Values
	events chan serverEvent
}

// readStateServer answers read session requests from per-request event
// scripts. The first event decides the response: an error becomes a non-2xx
// response, and anything else starts a 200 s2s body.
type readStateServer struct {
	attempts []*serverAttempt

	mu    sync.Mutex
	count int
}

func newReadStateServer(expected int) *readStateServer {
	s := &readStateServer{}
	for range expected {
		s.attempts = append(s.attempts, &serverAttempt{
			opened: make(chan struct{}),
			events: make(chan serverEvent, 64),
		})
	}
	return s
}

func (s *readStateServer) send(attempt int, event serverEvent) {
	s.attempts[attempt].events <- event
}

func (s *readStateServer) awaitRequest(attempt int) (url.Values, bool) {
	if attempt >= len(s.attempts) {
		return nil, false
	}
	a := s.attempts[attempt]
	select {
	case <-a.opened:
		return a.query, true
	case <-time.After(vectorWaitTimeout):
		return nil, false
	}
}

func (s *readStateServer) unexpected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(0, s.count-len(s.attempts))
}

func (s *readStateServer) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	index := s.count
	s.count++
	s.mu.Unlock()
	if index >= len(s.attempts) {
		return nil, errors.New("unexpected request")
	}
	a := s.attempts[index]
	a.query = req.URL.Query()
	close(a.opened)

	ctx := req.Context()
	var first serverEvent
	select {
	case first = <-a.events:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if first.status != 0 {
		return &http.Response{
			StatusCode: first.status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(first.body)),
			Request:    req,
		}, nil
	}

	body, w := io.Pipe()
	go func() {
		<-ctx.Done()
		_ = w.CloseWithError(ctx.Err())
	}()
	go func() {
		event := first
		for {
			switch {
			case event.end:
				_ = w.Close()
				return
			case event.disconnect:
				_ = w.CloseWithError(io.ErrUnexpectedEOF)
				return
			case event.status != 0:
				_, _ = w.Write(internalframing.CreateFrameWithStatus(event.body, true, internalframing.CompressionNone, event.status))
				_ = w.Close()
				return
			}
			if _, err := w.Write(event.frame); err != nil {
				return
			}
			select {
			case event = <-a.events:
			case <-ctx.Done():
				return
			}
		}
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"s2s/proto"}},
		Body:       body,
		Request:    req,
	}, nil
}
