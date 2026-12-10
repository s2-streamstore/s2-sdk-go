package s2

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
)

// failingThen fails the first n requests with a retryable 503, then calls ok.
func failingThen(n int32, ok func(*http.Request) *http.Response) (roundTripFunc, *atomic.Int32) {
	var requests atomic.Int32
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if requests.Add(1) <= n {
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
		}
		return ok(req), nil
	}), &requests
}

// spec: r1 T5b
func TestUnaryReadUnboundedRetriesPastMaxAttempts(t *testing.T) {
	rt, requests := failingThen(3, func(req *http.Request) *http.Response {
		return okResponse(req, bytes.NewReader(nil))
	})
	stream := newUnaryTestStreamClient(&http.Client{Transport: rt}, 1)

	if _, err := stream.Read(context.Background(), &ReadOptions{RetryPolicy: ReadRetryPolicyUnbounded}); err != nil {
		t.Fatalf("unbounded read: %v", err)
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("sent %d requests, want 4", got)
	}

	requests.Store(0)
	if _, err := stream.Read(context.Background(), &ReadOptions{}); err == nil {
		t.Fatal("budgeted read with MaxAttempts 1: want the first failure")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("budgeted read sent %d requests, want 1", got)
	}
}

// spec: r1 T5b
func TestReadSessionUnboundedRetriesPastMaxAttempts(t *testing.T) {
	frame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}})
	rt, requests := failingThen(3, func(req *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(frame)), Header: make(http.Header), Request: req}
	})
	stream := newFrameServedStreamClient(withUserAgent(rt))
	stream.basinClient.retryConfig = &RetryConfig{MaxAttempts: new(1), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)}

	session, err := stream.ReadSession(context.Background(), &ReadOptions{Count: new(uint64(1)), RetryPolicy: ReadRetryPolicyUnbounded})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	defer session.Close()
	if !session.Next() {
		t.Fatalf("want a record, got %v", session.Err())
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("sent %d requests, want 4", got)
	}
}
