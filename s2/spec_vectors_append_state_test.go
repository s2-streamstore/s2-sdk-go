//go:build specvectors

package s2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// pendingWindow is how long a pending submit or call must stay unsettled.
const pendingWindow = 100 * time.Millisecond

type appendStateVector struct {
	vectorCase
	Mode              string          `json:"mode"`
	MaxAttempts       *int            `json:"max_attempts"`
	MaxUnackedBytes   *uint64         `json:"max_unacked_bytes"`
	MaxBatchBytes     *uint64         `json:"max_batch_bytes"`
	MaxBatchRecords   *int            `json:"max_batch_records"`
	MatchSeqNum       *vectorNumber   `json:"match_seq_num"`
	AppendRetryPolicy string          `json:"append_retry_policy"`
	ConnectError      bool            `json:"connect_error"`
	Steps             json.RawMessage `json:"steps"`
}

type appendPosition struct {
	SeqNum    vectorNumber `json:"seq_num"`
	Timestamp vectorNumber `json:"timestamp"`
}

type appendAckJSON struct {
	Start appendPosition `json:"start"`
	End   appendPosition `json:"end"`
	Tail  appendPosition `json:"tail"`
}

type appendStateStep struct {
	Op string `json:"op"`
	ID string `json:"id"`
	// submit
	Records []struct {
		BodyLen   int           `json:"body_len"`
		Timestamp *vectorNumber `json:"timestamp"`
	} `json:"records"`
	BodyLen      *int          `json:"body_len"`
	Timestamp    *vectorNumber `json:"timestamp"`
	MatchSeqNum  *vectorNumber `json:"match_seq_num"`
	FencingToken *string       `json:"fencing_token"`
	// expect_request
	Attempt       int  `json:"attempt"`
	NewConnection bool `json:"new_connection"`
	Response      *struct {
		Status  int     `json:"status"`
		Code    *string `json:"code"`
		Message *string `json:"message"`
	} `json:"response"`
	// expect_send
	RecordCount int `json:"record_count"`
	// send_ack
	Start            *appendPosition `json:"start"`
	End              *appendPosition `json:"end"`
	Tail             *appendPosition `json:"tail"`
	ReconnectAdvised bool            `json:"reconnect_advised"`
	// send_error
	Status              int           `json:"status"`
	Code                *string       `json:"code"`
	Message             *string       `json:"message"`
	AssignableSeqNum    *vectorNumber `json:"assignable_seq_num"`
	CurrentFencingToken *string       `json:"current_fencing_token"`
	// flush, close
	Pending bool `json:"pending"`

	Expect json.RawMessage `json:"expect"`
	State  json.RawMessage `json:"state"`
}

// spec: r1 A1, A2, A3, A3a, A3b, A4, A4a, A4c, A5, A5a, A6a, A7, A8a, A8b, A8c
// spec: r1 A9a, A9b, A9c, A9d, A9e, C12, E5, T2c, T4, T6a, T6b, T9
func TestSpecVectorsAppendState(t *testing.T) {
	runVectors(t, "append_state.json", func(t *testing.T, c appendStateVector) {
		var steps []appendStateStep
		if err := json.Unmarshal(representable(c.Steps), &steps); err != nil {
			t.Fatalf("decode steps: %v", err)
		}

		server := startAppendServer(t)
		baseURL := server.url
		if c.ConnectError {
			baseURL = refusedURL(t)
		}
		retry := &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)}
		if c.MaxAttempts != nil {
			retry.MaxAttempts = c.MaxAttempts
		}
		if c.AppendRetryPolicy != "" {
			retry.AppendRetryPolicy = AppendRetryPolicy(c.AppendRetryPolicy)
		}
		client := newTestClient(t, &ClientOptions{
			Endpoints:   &Endpoints{Account: baseURL, Basin: baseURL},
			RetryConfig: retry,
		})
		stream := client.Basin("my-basin").Stream("s")

		// Canceling the opening context aborts the session (A8c).
		ctx, abort := context.WithCancel(context.Background())
		defer abort()
		var target appendTarget
		if c.Mode == "producer" {
			// Batches complete only when full, flushed, or closed.
			opts := &ProducerOptions{
				Linger:          new(time.Minute),
				MatchSeqNum:     c.MatchSeqNum.optionalUint64(t),
				MaxUnackedBytes: c.MaxUnackedBytes,
			}
			opts.MaxBatchRecords = c.MaxBatchRecords
			opts.MaxBatchBytes = c.MaxBatchBytes
			producer, err := stream.Producer(ctx, opts)
			if err != nil {
				t.Fatalf("Producer: %v", err)
			}
			target = &producerTarget{producer: producer}
		} else {
			session, err := stream.AppendSession(ctx, &AppendSessionOptions{MaxUnackedBytes: c.MaxUnackedBytes})
			if err != nil {
				t.Fatalf("AppendSession: %v", err)
			}
			target = &sessionTarget{session: session}
		}

		h := &appendHarness{t: t, client: client, target: target, server: server, ops: map[string]*appendOp{}}
		defer h.finish(abort)
		for i, step := range steps {
			h.run(fmt.Sprintf("step %d %s %s", i, step.Op, step.ID), step, abort)
		}
	})
}

// appendTarget is what the runner drives: an AppendSession or a Producer.
type appendTarget interface {
	// submit blocks until the input is accepted, and returns a way to wait
	// for its ack.
	submit(ctx context.Context, input *AppendInput) (func(context.Context) (appendOutcome, error), error)
	flush(ctx context.Context) error
	close() error
	// attemptEnded reports whether the session has observed the end of its
	// last attempt, or has closed, and responseReceived whether its current
	// attempt has the 200 response. They read session internals, since
	// nothing on the wire shows when the session has caught up with what the
	// server sent.
	attemptEnded() bool
	responseReceived() bool
}

// submitInput builds a submit step's input. A producer submits its one
// record.
func submitInput(t *testing.T, step appendStateStep) *AppendInput {
	t.Helper()
	input := &AppendInput{MatchSeqNum: step.MatchSeqNum.optionalUint64(t), FencingToken: step.FencingToken}
	for _, r := range step.Records {
		input.Records = append(input.Records, AppendRecord{Body: make([]byte, r.BodyLen), Timestamp: r.Timestamp.optionalUint64(t)})
	}
	if step.BodyLen != nil {
		input.Records = []AppendRecord{{Body: make([]byte, *step.BodyLen), Timestamp: step.Timestamp.optionalUint64(t)}}
	}
	return input
}

func sessionResponseReceived(s *AppendSession) bool {
	s.sessionMu.RLock()
	current := s.currentSession
	s.sessionMu.RUnlock()
	if current == nil {
		return false
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	return current.conn != nil
}

func sessionAttemptEnded(s *AppendSession) bool {
	s.closedMu.RLock()
	closed := s.closed
	s.closedMu.RUnlock()
	s.sessionMu.RLock()
	current := s.currentSession
	s.sessionMu.RUnlock()
	return closed || (current == nil && s.failuresPending.Load() == 0)
}

// appendOutcome is a settled ack: a batch ack, plus the record's seq_num for
// a producer.
type appendOutcome struct {
	ack    *AppendAck
	seqNum *uint64
}

type sessionTarget struct{ session *AppendSession }

func (s *sessionTarget) submit(ctx context.Context, input *AppendInput) (func(context.Context) (appendOutcome, error), error) {
	ticket, err := s.session.Submit(ctx, input)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (appendOutcome, error) {
		ack, err := ticket.Ack(ctx)
		return appendOutcome{ack: ack}, err
	}, nil
}

func (s *sessionTarget) flush(ctx context.Context) error { return s.session.Flush(ctx) }

func (s *sessionTarget) close() error { return s.session.Close() }

func (s *sessionTarget) attemptEnded() bool { return sessionAttemptEnded(s.session) }

func (s *sessionTarget) responseReceived() bool { return sessionResponseReceived(s.session) }

type producerTarget struct {
	producer *Producer
}

func (p *producerTarget) submit(ctx context.Context, input *AppendInput) (func(context.Context) (appendOutcome, error), error) {
	ticket, err := p.producer.Submit(ctx, input.Records[0])
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (appendOutcome, error) {
		ack, err := ticket.Ack(ctx)
		if err != nil {
			return appendOutcome{}, err
		}
		return appendOutcome{ack: &ack.Batch, seqNum: &ack.SeqNum}, nil
	}, nil
}

func (p *producerTarget) flush(ctx context.Context) error { return p.producer.Flush(ctx) }

func (p *producerTarget) close() error { return p.producer.Close() }

func (p *producerTarget) attemptEnded() bool { return sessionAttemptEnded(p.producer.session) }

func (p *producerTarget) responseReceived() bool { return sessionResponseReceived(p.producer.session) }

// appendOp is a submit, flush or close the runner started, keyed by step id.
type appendOp struct {
	settled chan struct{}
	err     error
	// ack is set once a submit is accepted.
	ack    func(context.Context) (appendOutcome, error)
	cancel context.CancelFunc
	// acceptancePending is set for a submit expected to be pending; its
	// first await settles acceptance only.
	acceptancePending bool
}

type appendHarness struct {
	t       *testing.T
	client  *Client
	target  appendTarget
	server  *appendServer
	attempt *appendAttempt
	// attempts holds every request the case took, in order.
	attempts []*appendAttempt
	ops      map[string]*appendOp
}

func (h *appendHarness) run(label string, step appendStateStep, abort context.CancelFunc) {
	t := h.t
	switch step.Op {
	case "check":
		h.checkState(label, step.Expect)
	case "submit":
		input := submitInput(t, step)
		ctx, cancel := context.WithCancel(context.Background())
		op := h.start(step.ID, cancel, func(op *appendOp) error {
			ack, err := h.target.submit(ctx, input)
			op.ack = ack
			return err
		})
		h.expectSubmit(label, op, step.Expect)
	case "cancel_submit":
		op := h.op(label, step.ID)
		op.cancel()
		h.wait(label, op)
	case "flush", "close":
		call := h.target.close
		if step.Op == "flush" {
			call = func() error { return h.target.flush(context.Background()) }
		}
		op := h.start(step.ID, func() {}, func(*appendOp) error { return call() })
		if step.Pending {
			h.expectPending(label, op)
			return
		}
		h.wait(label, op)
		h.expectResult(label, op.err, step.Expect)
		h.checkState(label, step.State)
	case "await":
		op := h.op(label, step.ID)
		h.wait(label, op)
		h.expectAwait(label, op, step.Expect)
		h.checkState(label, step.State)
	case "abort":
		abort()
	case "client_close":
		_ = h.client.Close()
	case "expect_request":
		h.checkUnexpectedSends(label, h.attempt)
		h.attempt = h.server.next(t, label)
		h.attempts = append(h.attempts, h.attempt)
		if got := h.attempt.header; got != fmt.Sprint(step.Attempt) {
			t.Errorf("%s: s2-attempt: got %q, want %d", label, got, step.Attempt)
		}
		if step.NewConnection && !h.attempt.newConnection {
			t.Errorf("%s: reused a connection, want a new one", label)
		}
		if r := step.Response; r != nil {
			h.attempt.send(serverAction{status: r.Status, body: errorJSON(r.Code, r.Message), beforeHeaders: true})
		} else {
			h.attempt.send(serverAction{respond: true})
			// Later server events then reach a session that has the response.
			h.waitFor(label, "the session never received the response", h.target.responseReceived)
		}
	case "expect_send":
		h.expectSend(label, step)
	case "send_ack":
		ack := &pb.AppendAck{Start: step.Start.proto(t), End: step.End.proto(t), Tail: step.Tail.proto(t)}
		data, err := proto.Marshal(ack)
		if err != nil {
			t.Fatalf("%s: marshal: %v", label, err)
		}
		frame := internalframing.CreateFrame(data, false, internalframing.CompressionNone)
		if step.ReconnectAdvised {
			frame[3] |= s2sReconnectAdvised
		}
		h.current(label).send(serverAction{frame: frame})
	case "send_error":
		h.current(label).send(serverAction{status: step.Status, body: step.errorBody(t)})
	case "send_clean_end":
		h.current(label).send(serverAction{end: true})
	case "send_truncated_end":
		h.current(label).send(serverAction{frame: []byte{0, 0}, end: true})
	case "send_malformed_frame":
		h.current(label).send(serverAction{frame: internalframing.CreateFrame([]byte{0xff, 0xff, 0xff}, false, internalframing.CompressionNone)})
	case opDisconnect:
		h.current(label).send(serverAction{disconnect: true})
	case "expect_attempt_closed":
		a := h.current(label)
		for _, done := range []chan struct{}{a.handlerDone, a.bodyDone} {
			select {
			case <-done:
			case <-time.After(vectorWaitTimeout):
				t.Fatalf("%s: attempt still open", label)
			}
		}
		// The next step must not race the session observing the end.
		h.waitFor(label, "the session never observed the end", h.target.attemptEnded)
	default:
		t.Fatalf("%s: unknown op", label)
	}
}

func (h *appendHarness) waitFor(label, failure string, done func() bool) {
	deadline := time.Now().Add(vectorWaitTimeout)
	for !done() {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s: %s", label, failure)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *appendHarness) start(id string, cancel context.CancelFunc, call func(*appendOp) error) *appendOp {
	op := &appendOp{settled: make(chan struct{}), cancel: cancel}
	h.ops[id] = op
	go func() {
		op.err = call(op)
		close(op.settled)
	}()
	return op
}

func (h *appendHarness) op(label, id string) *appendOp {
	op, ok := h.ops[id]
	if !ok {
		h.t.Fatalf("%s: no step started %s", label, id)
	}
	return op
}

func (h *appendHarness) wait(label string, op *appendOp) {
	select {
	case <-op.settled:
	case <-time.After(vectorWaitTimeout):
		h.t.Fatalf("%s: did not finish", label)
	}
}

func (h *appendHarness) expectPending(label string, op *appendOp) {
	select {
	case <-op.settled:
		h.t.Errorf("%s: finished (err %v), want pending", label, op.err)
	case <-time.After(pendingWindow):
	}
}

func (h *appendHarness) expectSubmit(label string, op *appendOp, expect json.RawMessage) {
	var outcome string
	if json.Unmarshal(expect, &outcome) == nil && outcome == "pending" {
		op.acceptancePending = true
		h.expectPending(label, op)
		return
	}
	h.wait(label, op)
	h.expectResult(label, op.err, expect)
}

// expectAwait checks a later outcome of a submit, flush or close.
func (h *appendHarness) expectAwait(label string, op *appendOp, expect json.RawMessage) {
	var want struct {
		Ack       *appendAckJSON `json:"ack"`
		RecordAck *struct {
			SeqNum vectorNumber   `json:"seq_num"`
			Batch  *appendAckJSON `json:"batch"`
		} `json:"record_ack"`
	}
	_ = json.Unmarshal(expect, &want)
	if op.acceptancePending {
		op.acceptancePending = false
		if want.Ack != nil || want.RecordAck != nil {
			h.t.Fatalf("%s: the first await of a pending submit settles acceptance, got %s", label, expect)
		}
		h.expectResult(label, op.err, expect)
		return
	}
	if want.Ack == nil && want.RecordAck == nil {
		var outcome string
		if json.Unmarshal(expect, &outcome) == nil && outcome == "accepted" {
			h.expectResult(label, op.err, json.RawMessage(`"ok"`))
			return
		}
		err := op.err
		if err == nil && op.ack != nil {
			_, err = h.ack(label, op)
		}
		h.expectResult(label, err, expect)
		return
	}
	if op.err != nil {
		h.t.Errorf("%s: not accepted: %s", label, describeAppendError(op.err))
		return
	}
	got, err := h.ack(label, op)
	if err != nil {
		h.t.Errorf("%s: got error %s, want an ack", label, describeAppendError(err))
		return
	}
	if want.Ack != nil {
		h.expectAck(label, got.ack, want.Ack)
		return
	}
	if got.seqNum == nil || *got.seqNum != want.RecordAck.SeqNum.uint64Value(h.t) {
		h.t.Errorf("%s: record seq_num: got %v, want %s", label, fmtOptional(got.seqNum), want.RecordAck.SeqNum)
	}
	if want.RecordAck.Batch != nil {
		h.expectAck(label, got.ack, want.RecordAck.Batch)
	}
}

func (h *appendHarness) ack(label string, op *appendOp) (appendOutcome, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vectorWaitTimeout)
	defer cancel()
	got, err := op.ack(ctx)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
		h.t.Fatalf("%s: ack did not arrive", label)
	}
	return got, err
}

func (h *appendHarness) expectAck(label string, got *AppendAck, want *appendAckJSON) {
	if g, w := fmtAck(got), want.String(h.t); g != w {
		h.t.Errorf("%s: ack: got %s, want %s", label, g, w)
	}
}

// expectResult checks an outcome that is "ok" or {"error": ...}.
func (h *appendHarness) expectResult(label string, err error, expect json.RawMessage) {
	t := h.t
	var outcome string
	if json.Unmarshal(expect, &outcome) == nil {
		if outcome != "ok" && outcome != "accepted" {
			t.Fatalf("%s: unexpected expect %s", label, expect)
		}
		if err != nil {
			t.Errorf("%s: got error %s, want %s", label, describeAppendError(err), outcome)
		}
		return
	}
	var want struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(expect, &want) != nil || want.Error == nil {
		t.Fatalf("%s: unexpected expect %s", label, expect)
	}
	if err == nil {
		t.Errorf("%s: succeeded, want error %s", label, want.Error)
		return
	}
	for _, problem := range appendErrorMismatches(t, err, want.Error) {
		t.Errorf("%s: %s", label, problem)
	}
}

func (h *appendHarness) expectSend(label string, step appendStateStep) {
	t := h.t
	a := h.current(label)
	a.expectsSends = true
	var input *pb.AppendInput
	select {
	case input = <-a.sends:
	case <-time.After(vectorWaitTimeout):
		t.Fatalf("%s: no batch sent", label)
	}
	if got := len(input.GetRecords()); got != step.RecordCount {
		t.Errorf("%s: record_count: got %d, want %d", label, got, step.RecordCount)
	}
	if got, want := fmtOptional(input.MatchSeqNum), fmtOptional(step.MatchSeqNum.optionalUint64(t)); got != want {
		t.Errorf("%s: match_seq_num: got %s, want %s", label, got, want)
	}
	if got, want := fmtToken(input.FencingToken), fmtToken(step.FencingToken); got != want {
		t.Errorf("%s: fencing_token: got %s, want %s", label, got, want)
	}
}

func (h *appendHarness) current(label string) *appendAttempt {
	if h.attempt == nil {
		h.t.Fatalf("%s: no request is open", label)
	}
	return h.attempt
}

// appendState is a case's expected A9 state. A session case counts batches
// and a Producer case counts records.
type appendState struct {
	Status         AppendSessionStatus `json:"status"`
	Failure        json.RawMessage     `json:"failure"`
	UnackedBytes   uint64              `json:"unacked_bytes"`
	UnackedBatches *uint64             `json:"unacked_batches"`
	AckedBatches   *uint64             `json:"acked_batches"`
	UnackedRecords *uint64             `json:"unacked_records"`
	AckedRecords   *uint64             `json:"acked_records"`
	LastAck        *ackPositions       `json:"last_ack"`
}

// checkState checks A9 state against one State snapshot.
func (h *appendHarness) checkState(label string, raw json.RawMessage) {
	t := h.t
	if raw == nil {
		return
	}
	var want appendState
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("%s: decode state: %v", label, err)
	}
	var (
		status       AppendSessionStatus
		failure      error
		unackedBytes uint64
		lastAck      *AppendAck
		counts       = map[string][2]*uint64{}
	)
	switch target := h.target.(type) {
	case *sessionTarget:
		s := target.session.State()
		status, failure, unackedBytes, lastAck = s.Status, s.Failure, s.UnackedBytes, s.LastAck
		counts["unacked_batches"] = [2]*uint64{&s.UnackedBatches, want.UnackedBatches}
		counts["acked_batches"] = [2]*uint64{&s.AckedBatches, want.AckedBatches}
	case *producerTarget:
		s := target.producer.State()
		status, failure, unackedBytes, lastAck = s.Status, s.Failure, s.UnackedBytes, s.LastAck
		counts["unacked_records"] = [2]*uint64{&s.UnackedRecords, want.UnackedRecords}
		counts["acked_records"] = [2]*uint64{&s.AckedRecords, want.AckedRecords}
	}
	if status != want.Status {
		t.Errorf("%s: status: got %q, want %q", label, status, want.Status)
	}
	if len(want.Failure) == 0 || isJSONNull(want.Failure) {
		if failure != nil {
			t.Errorf("%s: failure: got %s, want none", label, describeAppendError(failure))
		}
	} else if failure == nil {
		t.Errorf("%s: failure: got none, want %s", label, want.Failure)
	} else {
		for _, problem := range appendErrorMismatches(t, failure, want.Failure) {
			t.Errorf("%s: failure: %s", label, problem)
		}
	}
	if unackedBytes != want.UnackedBytes {
		t.Errorf("%s: unacked_bytes: got %d, want %d", label, unackedBytes, want.UnackedBytes)
	}
	for name, c := range counts {
		if got, w := c[0], c[1]; w != nil && *got != *w {
			t.Errorf("%s: %s: got %d, want %d", label, name, *got, *w)
		}
	}
	got, wantAck := lastAck, (*AppendAck)(nil)
	if want.LastAck != nil {
		pbAck := want.LastAck.pb(t)
		wantAck = &AppendAck{
			Start: StreamPosition{SeqNum: pbAck.Start.SeqNum, Timestamp: pbAck.Start.Timestamp},
			End:   StreamPosition{SeqNum: pbAck.End.SeqNum, Timestamp: pbAck.End.Timestamp},
			Tail:  StreamPosition{SeqNum: pbAck.Tail.SeqNum, Timestamp: pbAck.Tail.Timestamp},
		}
	}
	if (got == nil) != (wantAck == nil) || (got != nil && *got != *wantAck) {
		t.Errorf("%s: last_ack: got %+v, want %+v", label, got, wantAck)
	}
}

// finish aborts the session and then checks for requests and batches the
// case didn't expect.
func (h *appendHarness) finish(abort context.CancelFunc) {
	abort()
	for _, op := range h.ops {
		op.cancel()
	}
	done := make(chan struct{})
	go func() {
		_ = h.target.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(vectorWaitTimeout):
		h.t.Errorf("end: close did not finish after abort")
	}
	// Closing the server ends every request, so once each body reader has
	// stopped, every batch the session sent has been counted.
	h.server.close()
	for _, a := range h.attempts {
		select {
		case <-a.bodyDone:
		case <-time.After(vectorWaitTimeout):
			h.t.Errorf("end: a request body was never closed")
		}
		h.checkUnexpectedSends("end", a)
	}
	if n := h.server.unclaimed(); n > 0 {
		h.t.Errorf("end: opened %d unexpected request(s)", n)
	}
}

// checkUnexpectedSends reports batches a request carried beyond the case's
// expect_send steps. A reported batch is drained so it isn't reported again.
func (h *appendHarness) checkUnexpectedSends(label string, a *appendAttempt) {
	if a == nil || !a.expectsSends {
		return
	}
	n := 0
	for len(a.sends) > 0 {
		<-a.sends
		n++
	}
	if n > 0 {
		h.t.Errorf("%s: a request carried %d unexpected batch(es)", label, n)
	}
}

// appendErrorMismatches compares err with an expected error object, returning
// one line per mismatch.
func appendErrorMismatches(t *testing.T, err error, raw json.RawMessage) []string {
	t.Helper()
	var want struct {
		Type                string          `json:"type"`
		Status              *int            `json:"status"`
		Code                *string         `json:"code"`
		HasNoSideEffects    *bool           `json:"has_no_side_effects"`
		IsRetryable         *bool           `json:"is_retryable"`
		RootCause           *string         `json:"root_cause"`
		Failure             json.RawMessage `json:"failure"`
		FinalAttemptError   json.RawMessage `json:"final_attempt_error"`
		AssignableSeqNum    *vectorNumber   `json:"assignable_seq_num"`
		CurrentFencingToken *string         `json:"current_fencing_token"`
	}
	if e := json.Unmarshal(raw, &want); e != nil {
		t.Fatalf("unexpected error object: %s", raw)
	}
	var problems []string
	mismatch := func(field string, got, want any) {
		problems = append(problems, fmt.Sprintf("%s: got %v, want %v", field, got, want))
	}
	if got := errorKind(err); got != want.Type {
		mismatch("type", got, want.Type)
	}
	var s2Err *ServerError
	hasS2Err := errors.As(err, &s2Err)
	if want.Status != nil && (!hasS2Err || s2Err.Status != *want.Status) {
		mismatch("status", statusOf(s2Err, hasS2Err), *want.Status)
	}
	if want.Code != nil && (!hasS2Err || s2Err.Code != *want.Code) {
		mismatch("code", codeOf(s2Err, hasS2Err), *want.Code)
	}
	if want.HasNoSideEffects != nil && hasNoSideEffects(err) != *want.HasNoSideEffects {
		mismatch("has_no_side_effects", hasNoSideEffects(err), *want.HasNoSideEffects)
	}
	if want.IsRetryable != nil {
		// An error with no IsRetryable in its chain reads as not retryable.
		var retryable interface{ IsRetryable() bool }
		exposed := errors.As(err, &retryable)
		switch got := exposed && retryable.IsRetryable(); {
		case !exposed && *want.IsRetryable:
			problems = append(problems, fmt.Sprintf("is_retryable: not exposed by %T, want true", err))
		case got != *want.IsRetryable:
			mismatch("is_retryable", got, *want.IsRetryable)
		}
	}
	if want.RootCause != nil {
		if got := rootCauseKind(err); got != *want.RootCause {
			mismatch("root_cause", got, *want.RootCause)
		}
	}
	if want.Failure != nil {
		var closed *SessionClosedError
		switch {
		case !errors.As(err, &closed):
			problems = append(problems, fmt.Sprintf("failure: %T is not a SessionClosedError, want %s", err, want.Failure))
		case string(want.Failure) == "null":
			if closed.Failure() != nil {
				problems = append(problems, fmt.Sprintf("failure: got %s, want null", describeAppendError(closed.Failure())))
			}
		case closed.Failure() == nil:
			problems = append(problems, fmt.Sprintf("failure: got null, want %s", want.Failure))
		default:
			for _, p := range appendErrorMismatches(t, closed.Failure(), want.Failure) {
				problems = append(problems, "failure "+p)
			}
		}
	}
	if want.FinalAttemptError != nil {
		var indefinite *IndefiniteAppendError
		if errors.As(err, &indefinite) {
			for _, p := range appendErrorMismatches(t, indefinite.FinalAttemptError(), want.FinalAttemptError) {
				problems = append(problems, "final_attempt_error "+p)
			}
		}
	}
	var seqNum *SeqNumMismatchError
	if want.AssignableSeqNum != nil && errors.As(err, &seqNum) && seqNum.AssignableSeqNum != want.AssignableSeqNum.uint64Value(t) {
		mismatch("assignable_seq_num", seqNum.AssignableSeqNum, *want.AssignableSeqNum)
	}
	var token *FencingTokenMismatchError
	if want.CurrentFencingToken != nil && errors.As(err, &token) && token.CurrentFencingToken != *want.CurrentFencingToken {
		mismatch("current_fencing_token", token.CurrentFencingToken, *want.CurrentFencingToken)
	}
	return problems
}

func rootCauseKind(err error) string {
	var s2Err S2Error
	if errors.As(err, &s2Err) {
		return errorKind(s2Err.RootCause())
	}
	return errorKind(err)
}

func describeAppendError(err error) string {
	return fmt.Sprintf("%s (%v)", errorKind(err), err)
}

func statusOf(err *ServerError, ok bool) any {
	if !ok {
		return unsetLabel
	}
	return err.Status
}

func codeOf(err *ServerError, ok bool) any {
	if !ok {
		return unsetLabel
	}
	return err.Code
}

func fmtOptional(v *uint64) string {
	if v == nil {
		return unsetLabel
	}
	return fmt.Sprint(*v)
}

func fmtAck(ack *AppendAck) string {
	if ack == nil {
		return unsetLabel
	}
	return fmt.Sprintf("%s..%s tail %s", fmtPosition(&ack.Start), fmtPosition(&ack.End), fmtPosition(&ack.Tail))
}

func (a *appendAckJSON) String(t *testing.T) string {
	return fmt.Sprintf("%s..%s tail %s", fmtPosition(a.Start.position(t)), fmtPosition(a.End.position(t)), fmtPosition(a.Tail.position(t)))
}

func (p *appendPosition) position(t *testing.T) *StreamPosition {
	t.Helper()
	return &StreamPosition{SeqNum: p.SeqNum.uint64Value(t), Timestamp: p.Timestamp.uint64Value(t)}
}

func (p *appendPosition) proto(t *testing.T) *pb.StreamPosition {
	t.Helper()
	if p == nil {
		return nil
	}
	return &pb.StreamPosition{SeqNum: p.SeqNum.uint64Value(t), Timestamp: p.Timestamp.uint64Value(t)}
}

func (s appendStateStep) errorBody(t *testing.T) []byte {
	t.Helper()
	switch {
	case s.AssignableSeqNum != nil:
		return fmt.Appendf(nil, `{"seq_num_mismatch": %d}`, s.AssignableSeqNum.uint64Value(t))
	case s.CurrentFencingToken != nil:
		data, _ := json.Marshal(map[string]string{"fencing_token_mismatch": *s.CurrentFencingToken})
		return data
	default:
		return errorJSON(s.Code, s.Message)
	}
}

func errorJSON(code, message *string) []byte {
	fields := map[string]string{"message": ""}
	if code != nil {
		fields["code"] = *code
	}
	if message != nil {
		fields["message"] = *message
	}
	data, _ := json.Marshal(fields)
	return data
}

// refusedURL returns a URL whose port refuses connections.
func refusedURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

type connKey struct{}

// serverAction is one scripted server action on an append request.
type serverAction struct {
	// respond starts the 200 response.
	respond bool
	frame   []byte
	end     bool
	// disconnect resets the stream without a GOAWAY.
	disconnect bool
	// status, when set, is an error response if beforeHeaders, and a
	// terminal message otherwise.
	status        int
	body          []byte
	beforeHeaders bool
}

type appendAttempt struct {
	header        string
	newConnection bool
	actions       chan serverAction
	sends         chan *pb.AppendInput
	expectsSends  bool
	handlerDone   chan struct{}
	bodyDone      chan struct{}
}

func (a *appendAttempt) send(action serverAction) { a.actions <- action }

// appendServer is an h2c server whose append requests the runner scripts one
// action at a time.
type appendServer struct {
	url      string
	srv      *http.Server
	requests chan *appendAttempt

	mu    sync.Mutex
	conns map[string]bool
}

func startAppendServer(t *testing.T) *appendServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &appendServer{
		url:      "http://" + ln.Addr().String(),
		requests: make(chan *appendAttempt, 16),
		conns:    map[string]bool{},
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	s.srv = &http.Server{
		Handler:   s,
		Protocols: protocols,
		ErrorLog:  log.New(io.Discard, "", 0),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
	go func() { _ = s.srv.Serve(ln) }()
	return s
}

func (s *appendServer) next(t *testing.T, label string) *appendAttempt {
	t.Helper()
	select {
	case a := <-s.requests:
		return a
	case <-time.After(vectorWaitTimeout):
		t.Fatalf("%s: no request opened", label)
		return nil
	}
}

func (s *appendServer) unclaimed() int { return len(s.requests) }

func (s *appendServer) close() { _ = s.srv.Close() }

func (s *appendServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := &appendAttempt{
		header:      r.Header.Get("s2-attempt"),
		actions:     make(chan serverAction, 64),
		sends:       make(chan *pb.AppendInput, 64),
		handlerDone: make(chan struct{}),
		bodyDone:    make(chan struct{}),
	}
	defer close(a.handlerDone)
	s.mu.Lock()
	a.newConnection = !s.conns[r.RemoteAddr]
	s.conns[r.RemoteAddr] = true
	s.mu.Unlock()

	ctx := r.Context()
	go func() {
		defer close(a.bodyDone)
		frames := internalframing.NewFrameReader(r.Body)
		for {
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
			// Deliver a batch whenever there is room, even once the request
			// has ended, so the final check counts it.
			select {
			case a.sends <- input:
			default:
				select {
				case a.sends <- input:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	select {
	case s.requests <- a:
	case <-ctx.Done():
		return
	}

	rc := http.NewResponseController(w)
	for {
		var action serverAction
		select {
		case action = <-a.actions:
		case <-r.Context().Done():
			return
		}
		switch {
		case action.respond:
			w.WriteHeader(http.StatusOK)
			_ = rc.Flush()
		case action.beforeHeaders:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(action.status)
			_, _ = w.Write(action.body)
			return
		case action.disconnect:
			// Drop the whole connection, without a GOAWAY or stream reset.
			// Closing for writing first delivers what reached the socket
			// before the client sees the drop. Frames still in the server's
			// write buffer would be lost, so disconnect relies on the steps
			// before it waiting until the session has what they sent.
			conn := ctx.Value(connKey{}).(net.Conn)
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.CloseWrite()
			}
			select {
			case <-ctx.Done():
			case <-time.After(vectorWaitTimeout):
			}
			_ = conn.Close()
			return
		case action.status != 0:
			_, _ = w.Write(internalframing.CreateFrameWithStatus(action.body, true, internalframing.CompressionNone, action.status))
			return
		default:
			if action.frame != nil {
				_, _ = w.Write(action.frame)
				_ = rc.Flush()
			}
			if action.end {
				return
			}
		}
	}
}
