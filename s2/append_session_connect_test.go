package s2

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// spec: r1 A6a
func TestAppendSessionRefusedConnectionFailsWithConnectError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The transport stops reading the request before it reports the
		// failed dial, so the session's write fails first.
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()
			time.Sleep(time.Second)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		})
		retryConfig := &RetryConfig{MaxAttempts: 1}
		basin := &BasinClient{baseURL: "http://example.com/v1", accessToken: "token", retryConfig: retryConfig}
		basin.client = &Client{streamingClient: &http.Client{Transport: rt}}
		stream := &StreamClient{name: StreamName("test"), basinClient: basin}

		ctx := context.Background()
		session, err := stream.AppendSession(ctx, &AppendSessionOptions{RetryConfig: retryConfig})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		if err != nil {
			t.Fatal(err)
		}
		// A batch that was never sent has no side effects, so the error is
		// not wrapped as indefinite.
		_, err = ticket.Ack(ctx)
		var connectErr *ConnectError
		var indefiniteErr *IndefiniteAppendError
		if !errors.As(err, &connectErr) || errors.As(err, &indefiniteErr) {
			t.Fatalf("got %T %v, want a ConnectError", err, err)
		}
	})
}
