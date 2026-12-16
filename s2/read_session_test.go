package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

func buildReadBatchFrame(t *testing.T, records []*pb.SequencedRecord) []byte {
	t.Helper()
	return buildReadBatchFrameWithTail(t, records, nil)
}

func newFrameServedStreamClient(rt http.RoundTripper) *StreamClient {
	basinClient := &BasinClient{
		baseURL:     "http://example.com/v1",
		accessToken: newSecret("token"),
		retryConfig: &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)},
	}
	basinClient.client = &Client{
		streamingClient: &http.Client{Transport: rt},
	}
	return &StreamClient{
		name:        StreamName("test"),
		basinClient: basinClient,
	}
}

// spec: r1 R6a
func TestReadSessionDeliversRecordsInOrderAcrossBatches(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{
		{SeqNum: 0, Body: []byte("a")},
		{SeqNum: 1, Body: []byte("b")},
		{SeqNum: 2, Body: []byte("c")},
	}))
	body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{
		{SeqNum: 3, Body: []byte("d")},
		{SeqNum: 4, Body: []byte("e")},
	}))

	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	streamClient := newFrameServedStreamClient(rt)

	session, err := streamClient.ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("failed to open read session: %v", err)
	}
	defer session.Close()

	var got []uint64
	for session.Next() {
		got = append(got, session.Record().SeqNum)
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}

	want := []uint64{0, 1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("expected %d records, got %d (%v)", len(want), len(got), got)
	}
	for i, seq := range want {
		if got[i] != seq {
			t.Errorf("record %d: expected seq_num %d, got %d", i, seq, got[i])
		}
	}
}

func buildReadBatchFrameWithTail(t *testing.T, records []*pb.SequencedRecord, tail *pb.StreamPosition) []byte {
	t.Helper()
	data, err := proto.Marshal(&pb.ReadBatch{Records: records, Tail: tail})
	if err != nil {
		t.Fatalf("marshal read batch: %v", err)
	}
	return internalframing.CreateFrame(data, false, internalframing.CompressionNone)
}

type failingReadBody struct {
	data      *bytes.Reader
	fail      <-chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func newFailingReadBody(data []byte, fail <-chan struct{}) *failingReadBody {
	return &failingReadBody{
		data:   bytes.NewReader(data),
		fail:   fail,
		closed: make(chan struct{}),
	}
}

func (b *failingReadBody) Read(p []byte) (int, error) {
	if b.data.Len() > 0 {
		return b.data.Read(p)
	}
	select {
	case <-b.fail:
		return 0, io.ErrUnexpectedEOF
	case <-b.closed:
		return 0, io.ErrClosedPipe
	}
}

func (b *failingReadBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

// Close from another goroutine interrupts a Next blocked on the network.
//
// spec: r1 R6c, R9b
func TestReadSessionCloseInterruptsBlockedNext(t *testing.T) {
	started := make(chan struct{})
	body := newFailingReadBody(nil, make(chan struct{}))
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		close(started)
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
	})
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	done := make(chan bool, 1)
	go func() { done <- session.Next() }()
	defer func() {
		_ = session.Close()
		<-done
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("read did not start")
	}
	_ = session.Close()
	select {
	case ok := <-done:
		done <- ok // for the deferred drain
		if ok {
			t.Fatal("closed session returned a record")
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not interrupt Next")
	}
	// Only a stop condition ends iteration cleanly (spec R9b).
	if err := session.Err(); !isSessionClosed(err) || err.Error() != "read_session (stream=test): session closed" {
		t.Fatalf("expected the read session's SessionClosedError after close, got %v", err)
	}
}

func TestReadSessionCaughtUpAfterFinalRecord(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{
		{SeqNum: 0, Body: []byte("a")},
		{SeqNum: 1, Body: []byte("b")},
	}, &pb.StreamPosition{SeqNum: 2, Timestamp: 42}))

	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("failed to open read session: %v", err)
	}
	defer session.Close()

	if !session.Next() || session.Record().SeqNum != 0 {
		t.Fatal("expected record 0")
	}
	if next, ok := session.NextSeqNum(); !ok || next != 1 {
		t.Fatalf("expected read position 1 after record 0, got %d (known: %t)", next, ok)
	}
	if session.IsCaughtUp() {
		t.Fatal("caught up before Next returned the final record")
	}
	if !session.Next() || session.Record().SeqNum != 1 {
		t.Fatal("expected record 1")
	}
	if next, ok := session.NextSeqNum(); !ok || next != 2 {
		t.Fatalf("expected read position 2 after record 1, got %d (known: %t)", next, ok)
	}
	if !session.IsCaughtUp() {
		t.Fatal("expected caught up after the final record")
	}
	if session.Next() {
		t.Fatal("expected the session to end")
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
}

func TestReadSessionFatalErrorEndsIteration(t *testing.T) {
	body := internalframing.CreateFrameWithStatus(
		[]byte(`{"message":"bad read","code":"BAD_READ"}`),
		true,
		internalframing.CompressionNone,
		http.StatusBadRequest,
	)
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("failed to open read session: %v", err)
	}
	defer session.Close()

	for session.Next() {
	}
	var s2Err *ServerError
	if !errors.As(session.Err(), &s2Err) || s2Err.Code != "BAD_READ" || s2Err.Message != "bad read" {
		t.Fatalf("expected the BAD_READ ServerError, got %v", session.Err())
	}
}

// spec: r1 R6a
func TestReadSessionHeartbeatMarksCaughtUpWithoutRecords(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 5, Timestamp: 99}))

	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("failed to open read session: %v", err)
	}
	defer session.Close()

	if session.Next() {
		t.Fatalf("expected no records, got seq_num %d", session.Record().SeqNum)
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
	// State keeps its final values once the session ends (spec R7).
	if !session.IsCaughtUp() {
		t.Error("expected the heartbeat to leave the session caught up")
	}
	last := session.LastObservedTail()
	if last == nil || last.SeqNum != 5 || last.Timestamp != 99 {
		t.Errorf("expected last observed tail 5/99, got %v", last)
	}
}

func TestReadSessionDeliversRecordsBeforeFatalError(t *testing.T) {
	const batches = 10
	var body bytes.Buffer
	for i := range batches {
		body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{
			{SeqNum: uint64(i), Body: []byte("r")},
		}))
	}
	body.Write(internalframing.CreateFrameWithStatus(
		[]byte(`{"message":"bad read","code":"BAD_READ"}`),
		true,
		internalframing.CompressionNone,
		http.StatusBadRequest,
	))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("failed to open read session: %v", err)
	}
	defer session.Close()

	var got []uint64
	for session.Next() {
		got = append(got, session.Record().SeqNum)
	}
	if len(got) != batches {
		t.Fatalf("expected %d records before the fatal error, got %v", batches, got)
	}
	var s2Err *ServerError
	if !errors.As(session.Err(), &s2Err) || s2Err.Status != http.StatusBadRequest {
		t.Fatalf("expected the fatal error after buffered records, got %v", session.Err())
	}
	if next, ok := session.NextSeqNum(); !ok || next != batches {
		t.Fatalf("expected next read position %d, got %d (known: %t)", batches, next, ok)
	}
}

func TestReadSessionCleanEndRetriesWithoutStopOption(t *testing.T) {
	tests := []struct {
		name      string
		opts      *ReadOptions
		wantCalls int
		wantErr   bool
	}{
		{name: "no stop option", opts: nil, wantCalls: 2, wantErr: true},
		{name: "count", opts: &ReadOptions{Count: new(uint64(10))}, wantCalls: 1},
		{name: "wait", opts: &ReadOptions{Wait: new(uint32(5))}, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &staticStatusRoundTripper{status: http.StatusOK}
			session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), tt.opts)
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()

			if session.Next() {
				t.Fatal("unexpected record")
			}
			err = session.Err()
			var lostErr *ConnectionLostError
			if tt.wantErr && !errors.As(err, &lostErr) {
				t.Fatalf("expected ConnectionLostError, got %v", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected session error: %v", err)
			}
			if rt.calls != tt.wantCalls {
				t.Fatalf("expected %d requests, got %d", tt.wantCalls, rt.calls)
			}
		})
	}
}

func TestReadSessionDecodesCompressedErrorResponse(t *testing.T) {
	body, err := internalframing.Compress([]byte(`{"code":"invalid","message":"bad stream config"}`), internalframing.CompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Content-Encoding", "gzip")
		return &http.Response{
			StatusCode: http.StatusUnprocessableEntity,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     header,
			Request:    req,
		}, nil
	})
	stream := newFrameServedStreamClient(rt)
	stream.basinClient.compression = CompressionGzip
	session, err := stream.ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	if session.Next() {
		t.Fatal("unexpected record")
	}
	var s2Err *ServerError
	if !errors.As(session.Err(), &s2Err) || s2Err.Code != "invalid" || s2Err.Message != "bad stream config" {
		t.Fatalf("expected decoded server error, got %v", session.Err())
	}
}

func TestReadSession_ProtocolErrorsDoNotRetry(t *testing.T) {
	oversizedPayload := make([]byte, internalframing.MaxDecompressedSize+1)

	tests := []struct {
		name   string
		status int
		body   []byte
	}{
		{
			name:   "oversized s2s frame header",
			status: http.StatusOK,
			body:   []byte{0xFF, 0xFF, 0xFF, 0x00},
		},
		{
			name:   "terminal frame with 2xx status",
			status: http.StatusOK,
			body:   internalframing.CreateFrameWithStatus(nil, true, internalframing.CompressionNone, http.StatusOK),
		},
		{
			name:   "invalid protobuf ReadBatch",
			status: http.StatusOK,
			body:   internalframing.CreateFrame([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, false, internalframing.CompressionNone),
		},
		{
			name:   "oversized compressed frame",
			status: http.StatusOK,
			body:   internalframing.CreateFrame(oversizedPayload, false, internalframing.CompressionGzip),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: tt.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(tt.body)),
					Request:    req,
				}, nil
			})
			stream := newFrameServedStreamClient(rt)
			stream.basinClient.retryConfig.MaxAttempts = new(3)
			stream.basinClient.compression = CompressionGzip

			session, err := stream.ReadSession(context.Background(), nil)
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()

			if session.Next() {
				t.Fatal("unexpected record")
			}
			var protoErr *ProtocolError
			if !errors.As(session.Err(), &protoErr) {
				t.Fatalf("expected ProtocolError, got %v", session.Err())
			}
			if calls != 1 {
				t.Fatalf("expected protocol error not to retry, got %d requests", calls)
			}
		})
	}
}

// spec: r1 T6
func TestReadSession_ServerDrainingRespectsProgress(t *testing.T) {
	t.Run("persistent drain without progress exhausts retries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		calls := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader([]byte(`{"code":"server_draining","message":"draining"}`))),
				Request:    req,
			}, nil
		})
		stream := newFrameServedStreamClient(rt)
		stream.basinClient.retryConfig.MaxAttempts = new(3)

		session, err := stream.ReadSession(ctx, nil)
		if err != nil {
			t.Fatalf("open read session: %v", err)
		}
		defer session.Close()

		if session.Next() {
			t.Fatal("unexpected record")
		}
		if !isServerDraining(session.Err()) {
			t.Fatalf("expected server_draining error, got %v", session.Err())
		}
		if calls != 3 {
			t.Fatalf("expected 3 attempts, got %d", calls)
		}
	})

	t.Run("drain after heartbeat hands over without spending retry budget", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		var firstBody bytes.Buffer
		firstBody.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 0, Timestamp: 10}))
		firstBody.Write(internalframing.CreateFrameWithStatus(
			[]byte(`{"code":"server_draining","message":"draining"}`),
			true,
			internalframing.CompressionNone,
			http.StatusServiceUnavailable,
		))

		var secondBody bytes.Buffer
		secondBody.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{
			{SeqNum: 0, Timestamp: 10, Body: []byte("after-drain")},
		}, &pb.StreamPosition{SeqNum: 1, Timestamp: 20}))

		calls := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			body := secondBody.Bytes()
			if calls == 1 {
				body = firstBody.Bytes()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(body)),
				Request:    req,
			}, nil
		})
		stream := newFrameServedStreamClient(rt)
		stream.basinClient.retryConfig.MaxAttempts = new(1)

		session, err := stream.ReadSession(ctx, &ReadOptions{Wait: new(uint32(0))})
		if err != nil {
			t.Fatalf("open read session: %v", err)
		}
		defer session.Close()

		if !session.Next() {
			t.Fatalf("expected record after drain handover, err=%v", session.Err())
		}
		if got := string(session.Record().Body); got != "after-drain" {
			t.Fatalf("expected record body %q, got %q", "after-drain", got)
		}
		if session.Next() {
			t.Fatal("unexpected second record")
		}
		if err := session.Err(); err != nil {
			t.Fatalf("unexpected error after handover: %v", err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 requests, got %d", calls)
		}
	})
}

// spec: r1 R10
func TestReadSessionResumesBySeqNumAfterResolvingStart(t *testing.T) {
	var firstBody bytes.Buffer
	firstBody.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 10, Timestamp: 100}))
	firstBody.Write(internalframing.CreateFrameWithStatus(
		[]byte(`{"code":"server_draining","message":"draining"}`),
		true, internalframing.CompressionNone, http.StatusServiceUnavailable,
	))
	var secondBody bytes.Buffer
	secondBody.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{
		{SeqNum: 10, Timestamp: 105, Body: []byte("r10")},
	}, &pb.StreamPosition{SeqNum: 11, Timestamp: 110}))

	var queries []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		queries = append(queries, req.URL.RawQuery)
		b := secondBody.Bytes()
		if len(queries) == 1 {
			b = firstBody.Bytes()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(b)),
			Request:    req,
		}, nil
	})
	stream := newFrameServedStreamClient(rt)
	session, err := stream.ReadSession(context.Background(), &ReadOptions{
		Start: ReadFromTimestamp(99),
		Clamp: new(true),
		Wait:  new(uint32(0)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if !session.Next() || session.Record().SeqNum != 10 {
		t.Fatalf("expected record 10, err=%v", session.Err())
	}
	if session.Next() {
		t.Fatal("expected clean end")
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(queries) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(queries))
	}
	if got := queries[1]; got != "seq_num=10&wait=0" {
		t.Fatalf("expected resumed query %q (no timestamp/clamp), got %q", "seq_num=10&wait=0", got)
	}
}

func TestReadSessionMaxAttemptsOneDoesNotRetryAfterProgress(t *testing.T) {
	var firstBody bytes.Buffer
	firstBody.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("a")}}))
	firstBody.Write(internalframing.CreateFrameWithStatus(
		[]byte(`{"code":"unavailable","message":"boom"}`),
		true, internalframing.CompressionNone, http.StatusServiceUnavailable,
	))
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(firstBody.Bytes())),
			Request:    req,
		}, nil
	})
	stream := newFrameServedStreamClient(rt)
	stream.basinClient.retryConfig.MaxAttempts = new(1)

	session, err := stream.ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if !session.Next() || session.Record().SeqNum != 0 {
		t.Fatalf("expected record 0, err=%v", session.Err())
	}
	if session.Next() {
		t.Fatal("unexpected second record")
	}
	if session.Err() == nil {
		t.Fatal("expected 503 error when MaxAttempts=1")
	}
	if calls != 1 {
		t.Fatalf("expected 1 attempt with MaxAttempts=1 even after progress, got %d", calls)
	}
}

// A 416 fails the session, even on a resumed request, and its tail doesn't
// change session state.
//
// spec: r1 E2b, R7, T9
func TestReadSessionResumed416Fails(t *testing.T) {
	firstBody := buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{
		{SeqNum: 0, Body: []byte("a")},
	}, &pb.StreamPosition{SeqNum: 5, Timestamp: 10})
	failFirst := make(chan struct{})
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       newFailingReadBody(firstBody, failFirst),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusRequestedRangeNotSatisfiable,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte(`{"tail":{"seq_num":5,"timestamp":50}}`))),
			Request:    req,
		}, nil
	})
	stream := newFrameServedStreamClient(rt)
	session, err := stream.ReadSession(context.Background(), &ReadOptions{Count: new(uint64(10))})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if !session.Next() || session.Record().SeqNum != 0 {
		t.Fatalf("expected record 0, err=%v", session.Err())
	}
	close(failFirst)
	if session.Next() {
		t.Fatal("expected the resumed 416 to end the session")
	}
	var unwritten *ReadUnwrittenError
	if !errors.As(session.Err(), &unwritten) {
		t.Fatalf("expected ReadUnwrittenError, got %v", session.Err())
	}
	if next, ok := session.NextSeqNum(); !ok || next != 1 {
		t.Fatalf("expected NextSeqNum 1, got %d (known: %t)", next, ok)
	}
	if tail := session.LastObservedTail(); tail == nil || *tail != (StreamPosition{SeqNum: 5, Timestamp: 10}) || session.IsCaughtUp() {
		t.Fatalf("expected the 416's tail to be ignored, got tail %v caught up %t", tail, session.IsCaughtUp())
	}
}

func TestReadSessionCountExhaustedClosesWithoutNewRequest(t *testing.T) {
	firstBody := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("a")}})
	failFirst := make(chan struct{})
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       newFailingReadBody(firstBody, failFirst),
			Request:    req,
		}, nil
	})
	stream := newFrameServedStreamClient(rt)
	// With no retry budget left, only the stop condition can end this cleanly.
	stream.basinClient.retryConfig.MaxAttempts = new(1)
	session, err := stream.ReadSession(context.Background(), &ReadOptions{Count: new(uint64(1))})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if !session.Next() || session.Record().SeqNum != 0 {
		t.Fatalf("expected record 0, err=%v", session.Err())
	}
	close(failFirst)
	if session.Next() {
		t.Fatal("expected clean end after count reached")
	}
	if err := session.Err(); err != nil {
		t.Fatalf("expected nil error after count reached, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected no second request after count reached, got %d", calls)
	}
}

// server_draining on a unary call, and hot_server on a unary call or a
// session, retire the connection the response came on but still count as a
// retry: the next request goes on a new connection with s2-attempt 2, even
// after the session made progress.
//
// spec: r1 T6c
func TestDrainAndHotServerRetireConnectionAndCountAsRetry(t *testing.T) {
	errorResponse := func(status int, code string) func(*http.Request) *http.Response {
		return func(req *http.Request) *http.Response {
			resp := jsonResponse(status, "", `{"code":"`+code+`","message":"move"}`)
			resp.Request = req
			return resp
		}
	}
	readSession := func(count uint64) func(http.RoundTripper) error {
		return func(rt http.RoundTripper) error {
			session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Count: new(count)})
			if err != nil {
				return err
			}
			defer session.Close()
			for session.Next() {
			}
			return session.Err()
		}
	}
	unaryRead := func(rt http.RoundTripper) error {
		_, err := newUnaryTestStreamClient(&http.Client{Transport: rt}, 2).Read(context.Background(), &ReadOptions{Count: new(uint64(1))})
		return err
	}
	unaryCheckTail := func(rt http.RoundTripper) error {
		_, err := newUnaryTestStreamClient(&http.Client{Transport: rt}, 2).CheckTail(context.Background())
		return err
	}
	unaryOK := func(req *http.Request) *http.Response {
		return okResponse(req, strings.NewReader(`{"tail":{"seq_num":1,"timestamp":2}}`))
	}
	unaryReadOK := func(req *http.Request) *http.Response { return okResponse(req, bytes.NewReader(nil)) }
	accountMetrics := func(rt http.RoundTripper) error {
		client := newTestClient(t, &ClientOptions{
			Endpoints:   testEndpoints,
			HTTPClient:  &http.Client{Transport: rt},
			RetryConfig: &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)},
		})
		_, err := client.Metrics.Account(context.Background(), &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
		return err
	}
	metricsOK := func(req *http.Request) *http.Response { return okResponse(req, strings.NewReader(`{"values":[]}`)) }

	for _, tc := range []struct {
		name          string
		first, second func(*http.Request) *http.Response
		call          func(http.RoundTripper) error
	}{
		{"read/server_draining", errorResponse(http.StatusServiceUnavailable, "server_draining"), unaryReadOK, unaryRead},
		{"read/hot_server", errorResponse(http.StatusBadGateway, "hot_server"), unaryReadOK, unaryRead},
		{"check tail/server_draining", errorResponse(http.StatusServiceUnavailable, "server_draining"), unaryOK, unaryCheckTail},
		{"check tail/hot_server", errorResponse(http.StatusBadGateway, "hot_server"), unaryOK, unaryCheckTail},
		{"metrics/hot_server", errorResponse(http.StatusBadGateway, "hot_server"), metricsOK, accountMetrics},
		{
			"read session/hot_server after a record",
			func(req *http.Request) *http.Response {
				body := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}})
				body = append(body, internalframing.CreateFrameWithStatus(
					[]byte(`{"code":"hot_server","message":"move"}`), true, internalframing.CompressionNone, http.StatusBadGateway)...)
				return okResponse(req, bytes.NewReader(body))
			},
			func(req *http.Request) *http.Response {
				return okResponse(req, bytes.NewReader(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 1}})))
			},
			readSession(2),
		},
		{
			"read session/hot_server on open",
			errorResponse(http.StatusBadGateway, "hot_server"),
			func(req *http.Request) *http.Response {
				return okResponse(req, bytes.NewReader(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}})))
			},
			readSession(1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var dials int
			var conns []int
			var attempts []string
			pool := newSpreadTransport(func() http.RoundTripper {
				mu.Lock()
				dials++
				conn := dials
				mu.Unlock()
				return roundTripFunc(func(req *http.Request) (*http.Response, error) {
					mu.Lock()
					conns = append(conns, conn)
					attempts = append(attempts, req.Header.Get("s2-attempt"))
					n := len(conns)
					mu.Unlock()
					if n == 1 {
						return tc.first(req), nil
					}
					return tc.second(req), nil
				})
			})
			if err := tc.call(withUserAgent(pool)); err != nil {
				t.Fatalf("expected the retry to succeed, got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(conns) != 2 || conns[0] == conns[1] {
				t.Fatalf("expected the retry on a new connection, got connections %v", conns)
			}
			if !slices.Equal(attempts, []string{"1", "2"}) {
				t.Fatalf("s2-attempt: got %v, want [1 2]", attempts)
			}
		})
	}
}

// stallRoundTripper stalls until the request context ends, either before
// headers or while sending a 503 body.
type stallRoundTripper struct{ stallBody bool }

func (r stallRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !r.stallBody {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: ctxBlockedBody{req.Context()}, Header: make(http.Header), Request: req}, nil
}

type ctxBlockedBody struct{ ctx context.Context }

func (b ctxBlockedBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (ctxBlockedBody) Close() error { return nil }

// spec: r1 T7, T7b
func TestReadSessionRequestTimeoutEndsStalledAttempt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stallBody bool
	}{
		{name: "no response headers", stallBody: false},
		{name: "error body never completes", stallBody: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamClient := newFrameServedStreamClient(stallRoundTripper{stallBody: tc.stallBody})
			streamClient.basinClient.requestTimeout = 50 * time.Millisecond
			streamClient.basinClient.retryConfig.MaxAttempts = new(1)

			session, err := streamClient.ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()

			done := make(chan struct{})
			go func() {
				for session.Next() {
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("read session hung on a stalled response")
			}

			err = session.Err()
			if tc.stallBody {
				// A non-2xx response that began before the timeout is that
				// server error, with the status as its message (spec T7, E2).
				var s2Err *ServerError
				if !errors.As(err, &s2Err) || s2Err.Status != http.StatusServiceUnavailable || s2Err.Message != "503" {
					t.Fatalf("expected the 503 server error, got %v", err)
				}
				return
			}
			var timeoutErr *TimeoutError
			if !errors.As(err, &timeoutErr) {
				t.Fatalf("expected TimeoutError, got %v", err)
			}
		})
	}
}

func TestReadSessionTruncatedFrameIsConnectionLost(t *testing.T) {
	frame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("abc")}})
	streamClient := newFrameServedStreamClient(&staticStatusRoundTripper{status: http.StatusOK, body: frame[:len(frame)-1]})
	streamClient.basinClient.retryConfig.MaxAttempts = new(1)

	session, err := streamClient.ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	for session.Next() {
	}

	var lostErr *ConnectionLostError
	if err := session.Err(); !errors.As(err, &lostErr) {
		t.Fatalf("expected ConnectionLostError, got %v", err)
	}
}

// spec: r1 R7d, R9
func TestReadSessionCloseAfterStopConditionKeepsCleanEnd(t *testing.T) {
	frame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("a")}})
	streamClient := newFrameServedStreamClient(&staticStatusRoundTripper{status: http.StatusOK, body: frame})
	session, err := streamClient.ReadSession(context.Background(), &ReadOptions{Count: new(uint64(1))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	if !session.Next() {
		t.Fatalf("expected the only record, got err %v", session.Err())
	}

	// Delivering the final record of a count stop settles the session, so a
	// later close keeps the clean end (spec R9, R10c).
	if session.IsOpen() {
		t.Fatal("expected the session to close on its final record")
	}
	if err := session.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if session.Next() {
		t.Fatal("expected end of stream")
	}
	if err := session.Err(); err != nil {
		t.Fatalf("expected a clean end after the stop condition, got %v", err)
	}
}

func TestReadSessionRejectsInvalidBatches(t *testing.T) {
	heartbeat := buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 5, Timestamp: 50})
	records := func(tail *pb.StreamPosition, positions ...uint64) []byte {
		var recs []*pb.SequencedRecord
		for i := 0; i < len(positions); i += 2 {
			recs = append(recs, &pb.SequencedRecord{SeqNum: positions[i], Timestamp: positions[i+1]})
		}
		return buildReadBatchFrameWithTail(t, recs, tail)
	}
	later := &pb.StreamPosition{SeqNum: 9, Timestamp: 90}

	for _, tc := range []struct {
		name      string
		valid     []byte // defaults to the heartbeat
		delivered []uint64
		invalid   []byte
	}{
		{name: "seq_num below the cursor", invalid: records(later, 3, 60)},
		{
			name:      "seq_num repeated across batches",
			valid:     records(&pb.StreamPosition{SeqNum: 5, Timestamp: 50}, 4, 40),
			delivered: []uint64{4},
			invalid:   records(later, 4, 45),
		},
		{name: "seq_num repeated", invalid: records(later, 5, 60, 5, 60)},
		{name: "no successor", invalid: records(nil, math.MaxUint64, 60)},
		{name: "empty with no tail", invalid: records(nil)},
		{name: "tail regresses", invalid: records(&pb.StreamPosition{SeqNum: 6, Timestamp: 40})},
		{name: "timestamp below the cursor", invalid: records(later, 5, 40)},
		{name: "timestamp decreases", invalid: records(later, 5, 60, 6, 55)},
		{name: "tail not past the last record", invalid: records(&pb.StreamPosition{SeqNum: 5, Timestamp: 60}, 5, 60)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid := tc.valid
			if valid == nil {
				valid = heartbeat
			}
			rt := &staticStatusRoundTripper{status: http.StatusOK, body: append(append([]byte{}, valid...), tc.invalid...)}
			session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()

			var delivered []uint64
			for session.Next() {
				delivered = append(delivered, session.Record().SeqNum)
			}
			if !slices.Equal(delivered, tc.delivered) {
				t.Fatalf("expected only the valid records %v delivered, got %v", tc.delivered, delivered)
			}
			var protoErr *ProtocolError
			if !errors.As(session.Err(), &protoErr) {
				t.Fatalf("expected ProtocolError, got %v", session.Err())
			}
			if tail := session.LastObservedTail(); tail == nil || *tail != (StreamPosition{SeqNum: 5, Timestamp: 50}) {
				t.Errorf("expected last observed tail 5/50, got %v", tail)
			}
		})
	}
}

// spec: r1 R9d
func TestReadSessionAbortedByOpeningContext(t *testing.T) {
	// The response never begins, so only the abort can end the session.
	streamClient := newFrameServedStreamClient(stallRoundTripper{})
	ctx, abort := context.WithCancel(context.Background())
	session, err := streamClient.ReadSession(ctx, nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	done := make(chan struct{})
	go func() {
		for session.Next() {
		}
		close(done)
	}()
	abort()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("read session did not end after abort")
	}
	err = session.Err()
	if !isAborted(err, context.Canceled) {
		t.Fatalf("expected AbortedError wrapping context.Canceled, got %v", err)
	}
	if want := "read_session (stream=test): aborted: context canceled"; err.Error() != want {
		t.Fatalf("message: got %q, want %q", err.Error(), want)
	}
}

// Once a session is closed, a later abort has no effect (spec R9).
//
// spec: r1 R9
func TestReadSessionAbortAfterCloseKeepsClose(t *testing.T) {
	for range 20 {
		ctx, abort := context.WithCancel(context.Background())
		session, err := newFrameServedStreamClient(stallRoundTripper{}).ReadSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		session.Close()
		abort()
		session.Next()
		if err := session.Err(); !isSessionClosed(err) {
			t.Fatalf("expected SessionClosedError, got %v", err)
		}
	}
}

// countingFrameBody hands out one frame per Read and counts the reads.
type countingFrameBody struct {
	frames [][]byte
	reads  atomic.Int32
}

func (b *countingFrameBody) Read(p []byte) (int, error) {
	i := int(b.reads.Add(1)) - 1
	if i >= len(b.frames) {
		return 0, io.EOF
	}
	return copy(p, b.frames[i]), nil
}

func (b *countingFrameBody) Close() error { return nil }

// A session sends no request until iteration pulls, and reads only the frames
// iteration needs.
//
// spec: r1 R5, R6b
func TestReadSessionReadsOnlyWhenIterated(t *testing.T) {
	body := &countingFrameBody{}
	for i := range 5 {
		body.frames = append(body.frames, buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: uint64(i)}}))
	}
	var requests atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
	})
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	if n := requests.Load(); n != 0 {
		t.Fatalf("expected no request before iteration, got %d", n)
	}
	if !session.Next() || session.Record().SeqNum != 0 {
		t.Fatalf("expected record 0, err=%v", session.Err())
	}
	if n := body.reads.Load(); n != 1 {
		t.Fatalf("expected only the first frame read, got %d reads", n)
	}
}

// spec: r1 R8, R8a, R8b
func TestReadSessionUntilCaughtUpStopsAtTailAndStaysOpen(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}, {SeqNum: 1}}, &pb.StreamPosition{SeqNum: 3}))
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 3, Timestamp: 30}))
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 3, Timestamp: 30}}, nil))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	collect := func() []uint64 {
		var got []uint64
		for record, err := range session.UntilCaughtUp() {
			if err != nil {
				t.Fatalf("until caught up: %v", err)
			}
			got = append(got, record.SeqNum)
		}
		return got
	}
	// Breaking out mid-batch leaves record 1 buffered for Next (spec R8b).
	for record, err := range session.UntilCaughtUp() {
		if err != nil || record.SeqNum != 0 {
			t.Fatalf("expected record 0, got %d, %v", record.SeqNum, err)
		}
		break
	}
	if !session.Next() || session.Record().SeqNum != 1 {
		t.Fatalf("expected Next to return record 1, err=%v", session.Err())
	}
	// Record 1 leaves the session one behind the tail, so it keeps pulling
	// until the heartbeat catches it up, and stops before record 3.
	if got := collect(); len(got) != 0 {
		t.Fatalf("expected no more records before the heartbeat, got %v", got)
	}
	if !session.IsCaughtUp() {
		t.Fatal("expected the session to be caught up")
	}
	if got := collect(); len(got) != 0 {
		t.Fatalf("expected no records once caught up, got %v", got)
	}
	if !session.Next() || session.Record().SeqNum != 3 {
		t.Fatalf("expected Next to continue with record 3, err=%v", session.Err())
	}
}

// A reconnect the server advises after a failed attempt starts a fresh retry
// budget, so the new request is attempt 1 and can retry again.
//
// spec: r1 T4, T5a, T6a
func TestReadSessionHandoverRestoresRetryBudget(t *testing.T) {
	advised := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}})
	advised[3] |= 0x10 // reconnect advised
	last := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 1}})
	var mu sync.Mutex
	var attempts []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		attempts = append(attempts, req.Header.Get("s2-attempt"))
		n := len(attempts)
		mu.Unlock()
		switch n {
		case 1, 3:
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
		case 2:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(advised)), Header: make(http.Header), Request: req}, nil
		default:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(last)), Header: make(http.Header), Request: req}, nil
		}
	})
	stream := newFrameServedStreamClient(withUserAgent(rt))
	stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(2), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)}
	session, err := stream.ReadSession(context.Background(), &ReadOptions{Count: new(uint64(2))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	var got []uint64
	for session.Next() {
		got = append(got, session.Record().SeqNum)
	}
	if err := session.Err(); err != nil || !slices.Equal(got, []uint64{0, 1}) {
		t.Fatalf("expected records [0 1] and a clean end, got %v, %v", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"1", "2", "1", "2"}; !slices.Equal(attempts, want) {
		t.Fatalf("s2-attempt: got %v, want %v", attempts, want)
	}
}

// A heartbeat timeout fails the attempt and retires its connection for new
// requests.
//
// spec: r1 T7, T7d
func TestReadSessionHeartbeatTimeout(t *testing.T) {
	previous := tailWatchdogTimeout
	tailWatchdogTimeout = 50 * time.Millisecond
	t.Cleanup(func() { tailWatchdogTimeout = previous })

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := newFailingReadBody(nil, make(chan struct{}))
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
	})
	pool := newSpreadTransport(func() http.RoundTripper { return rt })
	stream := newFrameServedStreamClient(pool)
	stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(1)}
	session, err := stream.ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	if session.Next() {
		t.Fatal("expected no records")
	}
	var timeoutErr *TimeoutError
	if !errors.As(session.Err(), &timeoutErr) {
		t.Fatalf("expected TimeoutError, got %v", session.Err())
	}
	if n := pool.entryCount("http://example.com"); n != 0 {
		t.Fatalf("timed-out connection still in the pool (%d entries)", n)
	}
}

// A resumed request that sent a reduced wait and ends cleanly continues on a
// new request only if the session is caught up.
//
// spec: r1 R10d
func TestReadSessionWaitContinuesOnlyWhenCaughtUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tail  uint64
		waits []string
	}{
		{"caught up", 1, []string{"10", "7", "10"}},
		{"behind", 5, []string{"10", "7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var session *ReadSession
			heartbeat := buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 0})
			batch := buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}}, &pb.StreamPosition{SeqNum: tc.tail})
			var waits []string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				waits = append(waits, req.URL.Query().Get("wait"))
				var body io.ReadCloser
				switch len(waits) {
				case 1:
					// The heartbeat starts the wait clock, then the connection
					// breaks; moving the clock back 3s makes the retry send a
					// reduced wait.
					body = &hookedBody{data: heartbeat, onEnd: func() error {
						session.reader.stateMu.Lock()
						session.reader.lastTailAt = time.Now().Add(-3 * time.Second)
						session.reader.stateMu.Unlock()
						return io.ErrUnexpectedEOF
					}}
				case 2:
					body = io.NopCloser(bytes.NewReader(batch))
				default:
					body = io.NopCloser(bytes.NewReader(nil))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
			})
			stream := newFrameServedStreamClient(rt)
			stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Duration(0)), MaxBaseDelay: new(time.Duration(0))}
			var err error
			session, err = stream.ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0), Wait: new(uint32(10))})
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()
			for session.Next() {
			}
			if err := session.Err(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(waits, tc.waits) {
				t.Fatalf("waits sent: got %v, want %v", waits, tc.waits)
			}
		})
	}
}

// spec: r1 R10d
func TestReadSessionWaitContinuationSendsFullWait(t *testing.T) {
	var session *ReadSession
	setWaitClock := func(ago time.Duration) {
		session.reader.stateMu.Lock()
		session.reader.lastTailAt = time.Now().Add(-ago)
		session.reader.stateMu.Unlock()
	}
	first := buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}}, &pb.StreamPosition{SeqNum: 1})
	second := buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 1}}, &pb.StreamPosition{SeqNum: 2})
	var waits []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		waits = append(waits, req.URL.Query().Get("wait"))
		var body io.ReadCloser
		switch len(waits) {
		case 1:
			// The connection breaks 3s after the first record.
			body = &hookedBody{data: first, onEnd: func() error {
				setWaitClock(3 * time.Second)
				return io.ErrUnexpectedEOF
			}}
		case 2:
			// The request ends cleanly 7s after the second record.
			body = &hookedBody{data: second, onEnd: func() error {
				setWaitClock(7 * time.Second)
				return io.EOF
			}}
		default:
			body = io.NopCloser(bytes.NewReader(nil))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
	})
	stream := newFrameServedStreamClient(rt)
	stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Duration(0)), MaxBaseDelay: new(time.Duration(0))}
	var err error
	session, err = stream.ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0), Wait: new(uint32(10))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	for session.Next() {
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"10", "7", "10"}; !slices.Equal(waits, want) {
		t.Fatalf("waits sent: got %v, want %v", waits, want)
	}
}

// hookedBody returns data, then whatever onEnd returns.
type hookedBody struct {
	data  []byte
	onEnd func() error
}

func (b *hookedBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	return 0, b.onEnd()
}

func (b *hookedBody) Close() error { return nil }

// An unclamped seq_num start is the read position before any message, and
// the server must not report a position behind it. Other starts are unknown
// until the server reports a position.
//
// spec: r1 R6, R7a
func TestReadSessionKnowsAnUnclampedStart(t *testing.T) {
	behind := buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 3})
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: behind}
	stream := newFrameServedStreamClient(rt)

	clamped, err := stream.ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(5), Clamp: new(true)})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer clamped.Close()
	if next, ok := clamped.NextSeqNum(); ok {
		t.Fatalf("expected a clamped start to be unknown, got %d", next)
	}

	session, err := stream.ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(5)})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	if next, ok := session.NextSeqNum(); !ok || next != 5 {
		t.Fatalf("expected read position 5 before any message, got %d (known: %t)", next, ok)
	}
	if session.Next() {
		t.Fatal("expected no records")
	}
	var protocolErr *ProtocolError
	if !errors.As(session.Err(), &protocolErr) {
		t.Fatalf("expected a heartbeat behind the start to fail with ProtocolError, got %v", session.Err())
	}
}

// endsAfterCancelBody blocks until its request is canceled, then returns data
// and io.EOF, as a response that ends just as the request is canceled.
type endsAfterCancelBody struct {
	ctx  context.Context
	data []byte
}

func (b *endsAfterCancelBody) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func (b *endsAfterCancelBody) Close() error { return nil }

// spec: r1 T7d
func TestReadSessionKeepsAResponseEndThatArrivesWithTheHeartbeatTimeout(t *testing.T) {
	previous := tailWatchdogTimeout
	tailWatchdogTimeout = 50 * time.Millisecond
	t.Cleanup(func() { tailWatchdogTimeout = previous })

	connectionLost := func(err error) bool {
		var lost *ConnectionLostError
		return errors.As(err, &lost)
	}
	for _, tc := range []struct {
		name string
		data []byte
		// noStop opens the session with no stop option, so the server
		// ending the response means the connection was lost.
		noStop bool
		want   func(error) bool
	}{
		{name: "clean end", want: func(err error) bool { return err == nil }},
		{name: "malformed frame", data: []byte{0, 0, 0}, want: func(err error) bool {
			var protocolErr *ProtocolError
			return errors.As(err, &protocolErr)
		}},
		{name: "end with no stop option", noStop: true, want: connectionLost},
		{name: "cut off mid-frame", data: []byte{0, 0, 5, 0}, want: connectionLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := &endsAfterCancelBody{ctx: req.Context(), data: tc.data}
				return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
			})
			stream := newFrameServedStreamClient(rt)
			stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(1)}
			opts := &ReadOptions{Count: new(uint64(1))}
			if tc.noStop {
				opts = nil
			}
			session, err := stream.ReadSession(context.Background(), opts)
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			defer session.Close()
			if session.Next() {
				t.Fatal("expected no records")
			}
			if err := session.Err(); !tc.want(err) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// spec: r1 R9c
func TestReadSessionFailureFailsEveryLaterPull(t *testing.T) {
	rt := &staticStatusRoundTripper{status: http.StatusBadRequest, body: []byte(`{"code":"invalid","message":"bad"}`)}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	errorsYielded := func() []error {
		var errs []error
		for _, err := range session.UntilCaughtUp() {
			if err != nil {
				errs = append(errs, err)
			}
		}
		return errs
	}
	first := errorsYielded()
	var serverErr *ServerError
	if len(first) != 1 || !errors.As(first[0], &serverErr) {
		t.Fatalf("first loop yielded %v, want the ServerError once", first)
	}
	for _, pull := range []string{"second loop", "third loop"} {
		if errs := errorsYielded(); len(errs) != 1 || errs[0] != first[0] {
			t.Fatalf("%s yielded %v, want the same error once", pull, errs)
		}
	}
	for range 2 {
		if session.Next() || session.Err() != first[0] {
			t.Fatalf("Next: got %v, want false with the same error", session.Err())
		}
	}
}

// spec: r1 R9b
func TestReadSessionUntilCaughtUpFailsEveryLoopAfterClose(t *testing.T) {
	rt := &staticStatusRoundTripper{status: http.StatusOK}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	_ = session.Close()
	for i := range 2 {
		var got error
		for _, err := range session.UntilCaughtUp() {
			got = err
		}
		var closed *SessionClosedError
		if !errors.As(got, &closed) {
			t.Fatalf("loop %d: got %v, want a SessionClosedError", i+1, got)
		}
	}
}

type chunkThenBlockReader struct {
	data   []byte
	reads  atomic.Int32
	closed chan struct{}
	once   sync.Once
}

func (r *chunkThenBlockReader) Read(p []byte) (int, error) {
	if r.reads.Add(1) == 1 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	<-r.closed
	return 0, io.ErrClosedPipe
}

func (r *chunkThenBlockReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

// A frame already buffered in FrameReader is consumed without arming the
// heartbeat timer or performing another transport read.
//
// spec: r1 T7d, R6b
func TestReadSessionConsumesBufferedFrameWithoutArmingHeartbeatTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		twoFrames := append(
			buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}}),
			buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 1}})...,
		)
		var body *chunkThenBlockReader
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body = &chunkThenBlockReader{data: twoFrames, closed: make(chan struct{})}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		})
		stream := newFrameServedStreamClient(rt)
		stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(1)}
		session, err := stream.ReadSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0)})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()

		if !session.Next() || session.Record().SeqNum != 0 {
			t.Fatalf("first record: got %+v, err=%v", session.Record(), session.Err())
		}
		if got := body.reads.Load(); got != 1 {
			t.Fatalf("reads after first frame = %d, want 1", got)
		}

		// Park longer than tailWatchdogTimeout; the second frame is already buffered.
		time.Sleep(tailWatchdogTimeout + 5*time.Second)
		start := time.Now()
		if !session.Next() || session.Record().SeqNum != 1 {
			t.Fatalf("second record: got %+v, err=%v", session.Record(), session.Err())
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("buffered frame took %v, want 0", elapsed)
		}
		if got := body.reads.Load(); got != 1 {
			t.Fatalf("reads after buffered second frame = %d, want 1", got)
		}

		// Next pull must hit the network and time out after tailWatchdogTimeout.
		start = time.Now()
		if session.Next() {
			t.Fatal("expected third Next() to fail with heartbeat timeout")
		}
		var timeoutErr *TimeoutError
		if !errors.As(session.Err(), &timeoutErr) {
			t.Fatalf("third Next() err = %v, want TimeoutError", session.Err())
		}
		if elapsed := time.Since(start); elapsed != tailWatchdogTimeout {
			t.Fatalf("heartbeat timeout elapsed = %v, want %v", elapsed, tailWatchdogTimeout)
		}
	})
}

// Close is atomic with record delivery and R7 state updates: once Close
// returns, IsOpen is false and R7 state never mutates, and if the final
// count-bounded record was delivered first, Close does not overwrite the clean end.
//
// spec: r1 R9, R7d
func TestReadSessionCloseIsAtomicWithRecordDeliveryAndState(t *testing.T) {
	records := make([]*pb.SequencedRecord, 20)
	for i := range records {
		records[i] = &pb.SequencedRecord{SeqNum: uint64(i), Timestamp: uint64(i + 1)}
	}
	frame := buildReadBatchFrameWithTail(t, records, &pb.StreamPosition{SeqNum: 20, Timestamp: 20})

	for range 50 {
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(frame)),
				Request:    req,
			}, nil
		})
		stream := newFrameServedStreamClient(rt)
		session, err := stream.ReadSession(context.Background(), &ReadOptions{
			Start: ReadFromSeqNum(0),
			Count: new(uint64(len(records))),
		})
		if err != nil {
			t.Fatal(err)
		}

		var delivered int
		done := make(chan struct{})
		go func() {
			defer close(done)
			for session.Next() {
				delivered++
			}
		}()

		// Concurrently close the session while iteration delivers records.
		_ = session.Close()
		isOpenAfterClose := session.IsOpen()
		seqAfterClose, hasSeqAfterClose := session.NextSeqNum()
		caughtUpAfterClose := session.IsCaughtUp()

		<-done

		if isOpenAfterClose {
			t.Fatal("IsOpen() was true after Close()")
		}

		seqFinal, hasSeqFinal := session.NextSeqNum()
		if hasSeqFinal != hasSeqAfterClose || seqFinal != seqAfterClose {
			t.Fatalf("NextSeqNum mutated after Close(): (%d,%v) -> (%d,%v)", seqAfterClose, hasSeqAfterClose, seqFinal, hasSeqFinal)
		}
		if session.IsCaughtUp() != caughtUpAfterClose {
			t.Fatalf("IsCaughtUp mutated after Close(): %v -> %v", caughtUpAfterClose, session.IsCaughtUp())
		}
		if delivered == len(records) {
			if session.Err() != nil {
				t.Fatalf("final count record delivered, yet Err() = %v (want nil)", session.Err())
			}
		} else {
			var closedErr *SessionClosedError
			if !errors.As(session.Err(), &closedErr) {
				t.Fatalf("delivered %d/%d records before Close(), yet Err() = %v (want SessionClosedError)", delivered, len(records), session.Err())
			}
		}
	}
}

// spec: r1 R6d
func TestReadSessionEventsYieldHeartbeatsBetweenRecords(t *testing.T) {
	var body bytes.Buffer
	// The tail on a batch of records is not a heartbeat.
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}, {SeqNum: 1}, {SeqNum: 2}}, &pb.StreamPosition{SeqNum: 4}))
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 4, Timestamp: 40}))
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 4, Timestamp: 40}}, nil))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	// Breaking out leaves record 1 buffered for Next.
	for event, err := range session.Events() {
		if err != nil || event.Heartbeat != nil || event.Record.SeqNum != 0 {
			t.Fatalf("expected record 0, got %+v, %v", event, err)
		}
		break
	}
	if !session.Next() || session.Record().SeqNum != 1 {
		t.Fatalf("expected Next to return record 1, err=%v", session.Err())
	}

	got := make([]string, 0, 3)
	for event, err := range session.Events() {
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		if tail := event.Heartbeat; tail != nil {
			got = append(got, fmt.Sprintf("heartbeat %d/%d", tail.SeqNum, tail.Timestamp))
			// The session's state already reflects the heartbeat.
			if next, ok := session.NextSeqNum(); !ok || next != 4 || !session.IsCaughtUp() {
				t.Fatalf("at the heartbeat: next seq %d (%v), caught up %v", next, ok, session.IsCaughtUp())
			}
			continue
		}
		got = append(got, fmt.Sprintf("record %d", event.Record.SeqNum))
		if event.Record.SeqNum == 4 {
			break
		}
	}
	if want := []string{"record 2", "heartbeat 4/40", "record 4"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}

// spec: r1 R6d, R9c
func TestReadSessionEventsFailEveryLoopAfterAFailure(t *testing.T) {
	rt := &staticStatusRoundTripper{status: http.StatusBadRequest, body: []byte(`{"code":"invalid","message":"bad"}`)}
	session, err := newFrameServedStreamClient(rt).ReadSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	var first error
	for range 2 {
		var errs []error
		for _, err := range session.Events() {
			errs = append(errs, err)
		}
		var serverErr *ServerError
		if len(errs) != 1 || !errors.As(errs[0], &serverErr) || (first != nil && errs[0] != first) {
			t.Fatalf("loop yielded %v, want the same ServerError once", errs)
		}
		first = errs[0]
	}
}
