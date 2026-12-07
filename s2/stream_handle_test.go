package s2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// spec: r1 C2, C4, C9, E7
func TestStreamWithOptionsRejectsInvalidOptions(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	basin := client.Basin("my-basin")
	for _, tc := range []struct {
		name   string
		basin  *BasinClient
		stream StreamName
		opts   *StreamOptions
	}{
		{"invalid basin", client.Basin("bad"), "s", nil},
		{"empty name", basin, "", nil},
		{`name ".."`, basin, "..", nil},
		{"zero encryption key", basin, "s", &StreamOptions{EncryptionKey: &EncryptionKey{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := tc.basin.StreamWithOptions(tc.stream, tc.opts)
			var validation *ValidationError
			if !errors.As(err, &validation) || stream != nil {
				t.Fatalf("got stream=%v err=%v, want a ValidationError", stream, err)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "stream (") || !strings.Contains(msg, "basin="+tc.basin.name) {
				t.Fatalf("error %q missing operation/basin label", msg)
			}
			if tc.stream != "" && !strings.Contains(msg, "stream="+string(tc.stream)) {
				t.Fatalf("error %q missing stream label", msg)
			}
		})
	}
}

// Calls on StreamsClient for an invalid basin name fail with ValidationError
// before checking context cancellation or sending any request.
//
// spec: r1 C9
func TestStreamsClientRejectsInvalidBasinBeforeContextCheck(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	basin := client.Basin("bad")
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := map[string]func() error{
		"List":        func() error { _, err := basin.Streams.List(canceledCtx, nil); return err },
		"Create":      func() error { _, err := basin.Streams.Create(canceledCtx, CreateStreamArgs{Stream: "s"}); return err },
		"Ensure":      func() error { _, err := basin.Streams.Ensure(canceledCtx, EnsureStreamArgs{Stream: "s"}); return err },
		"Delete":      func() error { return basin.Streams.Delete(canceledCtx, "s") },
		"GetConfig":   func() error { _, err := basin.Streams.GetConfig(canceledCtx, "s"); return err },
		"Reconfigure": func() error { _, err := basin.Streams.Reconfigure(canceledCtx, ReconfigureStreamArgs{Stream: "s"}); return err },
	}
	for name, call := range calls {
		var validation *ValidationError
		if err := call(); !errors.As(err, &validation) {
			t.Errorf("%s: got %T (%v), want ValidationError", name, err, err)
		}
	}
}

func TestStreamWithInvalidNameFailsEveryCall(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("sent a request")
		return nil, errors.New("sent a request")
	})
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}
	ctx := context.Background()
	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	for _, streamName := range []StreamName{"", ".", ".."} {
		stream := client.Basin("my-basin").Stream(streamName)
		calls := map[string]func() error{
			"Append":    func() error { _, err := stream.Append(ctx, input); return err },
			"Read":      func() error { _, err := stream.Read(ctx, nil); return err },
			"CheckTail": func() error { _, err := stream.CheckTail(ctx); return err },
			"ReadSession": func() error {
				_, err := stream.ReadSession(ctx, nil)
				return err
			},
			"AppendSession": func() error { _, err := stream.AppendSession(ctx, nil); return err },
			"Producer":      func() error { _, err := stream.Producer(ctx, nil); return err },
		}
		for name, call := range calls {
			var validation *ValidationError
			if err := call(); !errors.As(err, &validation) {
				t.Errorf("%q %s: got %v, want a ValidationError", streamName, name, err)
			}
		}
	}
}

// spec: r1 C2
func TestStreamRetryConfigAppliesToEveryCallOnTheHandle(t *testing.T) {
	var attempts atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
	})
	noDelay := Ptr(time.Duration(0))
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: noDelay, MaxBaseDelay: noDelay},
	})
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}
	basin := client.Basin("my-basin")
	derived, err := basin.StreamWithOptions("s", &StreamOptions{RetryConfig: &RetryConfig{MaxAttempts: 1}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	calls := map[string]func(*StreamClient){
		"Append":    func(s *StreamClient) { _, _ = s.Append(ctx, input) },
		"Read":      func(s *StreamClient) { _, _ = s.Read(ctx, nil) },
		"CheckTail": func(s *StreamClient) { _, _ = s.CheckTail(ctx) },
		"ReadSession": func(s *StreamClient) {
			session, err := s.ReadSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			session.Next()
			_ = session.Close()
		},
		"AppendSession": func(s *StreamClient) {
			session, err := s.AppendSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ticket, err := session.Submit(ctx, input); err == nil {
				_, _ = ticket.Ack(ctx)
			}
			_ = session.Close()
		},
		"Producer": func(s *StreamClient) {
			producer, err := s.Producer(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("x")}); err == nil {
				_, _ = ticket.Ack(ctx)
			}
			_ = producer.Close()
		},
	}
	for name, call := range calls {
		for _, tc := range []struct {
			stream *StreamClient
			want   int32
		}{{derived, 1}, {basin.Stream("s"), 3}} {
			attempts.Store(0)
			call(tc.stream)
			if got := attempts.Load(); got != tc.want {
				t.Errorf("%s: got %d attempts, want %d", name, got, tc.want)
			}
		}
	}
	if ctx.Err() != nil {
		t.Fatal("calls timed out")
	}
}
