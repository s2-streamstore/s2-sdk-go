package s2

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// spec: r1 T7c
func TestAppendSessionAckTimerStartsWhenResponseBegins(t *testing.T) {
	synctest.Test(t, testAppendSessionAckTimerStartsWhenResponseBegins)
}

func testAppendSessionAckTimerStartsWhenResponseBegins(t *testing.T) {
	const requestTimeout = 5 * time.Second
	ctx := context.Background()

	ack, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: 0},
		End:   &pb.StreamPosition{SeqNum: 1},
		Tail:  &pb.StreamPosition{SeqNum: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The response begins after most of the timeout, and the ack follows
	// after most of another. The batch waits longer than the timeout in
	// total, so it times out unless its timer restarts when the response
	// begins.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		go func() {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}()
		time.Sleep(3 * requestTimeout / 4)
		body, writer := io.Pipe()
		go func() {
			time.Sleep(3 * requestTimeout / 4)
			_, _ = writer.Write(framing.CreateFrame(ack, false, framing.CompressionNone))
		}()
		go func() {
			<-req.Context().Done()
			_ = writer.CloseWithError(req.Context().Err())
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
	})
	retryConfig := &RetryConfig{MaxAttempts: 1}
	basin := &BasinClient{baseURL: "http://example.com/v1", accessToken: "token", retryConfig: retryConfig, requestTimeout: requestTimeout}
	basin.client = &Client{streamingClient: &http.Client{Transport: rt}}
	stream := &StreamClient{name: StreamName("test"), basinClient: basin}

	session, err := stream.AppendSession(ctx, &AppendSessionOptions{RetryConfig: retryConfig})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("ack: %v", err)
	}
}
