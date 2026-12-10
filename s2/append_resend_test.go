package s2

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

// newResettingServer returns the address of an h2c server that reads each
// request's whole body, as if it processed the request, and then resets the
// stream with PROTOCOL_ERROR. received counts the bodies it read.
func newResettingServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var received atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				preface := make([]byte, len(http2.ClientPreface))
				if _, err := io.ReadFull(conn, preface); err != nil {
					return
				}
				framer := http2.NewFramer(conn, conn)
				if framer.WriteSettings() != nil {
					return
				}
				for {
					frame, err := framer.ReadFrame()
					if err != nil {
						return
					}
					switch frame := frame.(type) {
					case *http2.SettingsFrame:
						if !frame.IsAck() && framer.WriteSettingsAck() != nil {
							return
						}
					case *http2.DataFrame:
						if frame.StreamEnded() {
							received.Add(1)
							if framer.WriteRSTStream(frame.StreamID, http2.ErrCodeProtocol) != nil {
								return
							}
						}
					}
				}
			}()
		}
	}()
	return "http://" + listener.Addr().String(), &received
}

// net/http resends a request after some stream resets. A server that reset
// the stream after reading the body may have processed it, so the append is
// not sent again behind the SDK's retry policy.
//
// spec: r1 T2c, T4
func TestAppendIsNotResentAfterItsBodyWasSent(t *testing.T) {
	endpoint, received := newResettingServer(t)
	client := newTestClient(t, &ClientOptions{
		Endpoints: &Endpoints{Account: endpoint, Basin: endpoint},
		RetryConfig: &RetryConfig{
			MaxAttempts:       new(3),
			MinBaseDelay:      new(time.Millisecond),
			MaxBaseDelay:      new(time.Millisecond),
			AppendRetryPolicy: AppendRetryPolicyNoSideEffects,
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := client.Basin("my-basin").Stream("s").Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	var lost *ConnectionLostError
	if !errors.As(err, &lost) || lost.HasNoSideEffects() {
		t.Fatalf("got %v, want a ConnectionLostError that may have taken effect", err)
	}
	if got := received.Load(); got != 1 {
		t.Fatalf("the server received the append %d times, want 1", got)
	}
}
