package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// spec: r1 E2, C6
func TestOversizedCompressedErrorBodyFailsWithItsStatus(t *testing.T) {
	oversizedGzip, err := internalframing.Compress(make([]byte, internalframing.MaxDecompressedSize+1), internalframing.CompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		// redirect sends the response through userAgentRoundTripper, which
		// fails a 3xx inside RoundTrip.
		redirect bool
		// afterTimeout answers only once the request timer has fired.
		afterTimeout bool
		call         func(context.Context, *StreamClient) error
	}{
		{name: "unary", status: http.StatusInternalServerError, call: checkTail},
		{name: "read session", status: http.StatusInternalServerError, call: readOne},
		{name: "read session redirect", status: http.StatusTemporaryRedirect, redirect: true, call: readOne},
		{name: "read session after request timeout", status: http.StatusInternalServerError, afterTimeout: true, call: readOne},
		{name: "append session", status: http.StatusInternalServerError, call: appendOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rt http.RoundTripper = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					go func() {
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
					}()
				}
				if tc.afterTimeout {
					<-req.Context().Done()
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Content-Encoding": {"gzip"}},
					Body:       io.NopCloser(bytes.NewReader(oversizedGzip)),
					Request:    req,
				}, nil
			})
			if tc.redirect {
				rt = userAgentRoundTripper{base: rt}
			}
			opts := &ClientOptions{Endpoints: testEndpoints, RetryConfig: &RetryConfig{MaxAttempts: 1}}
			if tc.afterTimeout {
				opts.RequestTimeout = 10 * time.Millisecond
			}
			client := newTestClient(t, opts)
			client.httpClient = &http.Client{Transport: rt}
			client.streamingClient = &http.Client{Transport: rt}
			stream := client.Basin("my-basin").Stream("s")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			err := tc.call(ctx, stream)
			var serverErr *ServerError
			if !errors.As(err, &serverErr) || serverErr.Status != tc.status {
				t.Fatalf("got %v, want a ServerError with status %d", err, tc.status)
			}
		})
	}
}

func checkTail(ctx context.Context, stream *StreamClient) error {
	_, err := stream.CheckTail(ctx)
	return err
}

func readOne(ctx context.Context, stream *StreamClient) error {
	session, err := stream.ReadSession(ctx, nil)
	if err != nil {
		return err
	}
	defer session.Close()
	session.Next()
	return session.Err()
}

func appendOne(ctx context.Context, stream *StreamClient) error {
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		return err
	}
	defer session.Close()
	ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		return err
	}
	_, ackErr := ticket.Ack(ctx)
	if ackErr == nil {
		return nil
	}
	// Return the session's terminal failure (spec A8b): if 500 arrived before
	// req.Body.Read copied the batch, ticket.Ack returns SessionClosedError
	// wrapping it (spec A6a).
	if closeErr := session.Close(); closeErr != nil {
		return closeErr
	}
	return ackErr
}

// spec: r1 E2
func TestErrorBodyTooLargeToReadFailsWithItsStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		want string
	}{
		{name: "fits", size: maxErrorBodyBytes, want: strings.Repeat("x", maxErrorBodyBytes)},
		{name: "too large", size: maxErrorBodyBytes + 1, want: "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := parseHTTPError(&http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", tc.size))),
			})
			var serverErr *ServerError
			if !errors.As(err, &serverErr) || serverErr.Status != http.StatusInternalServerError {
				t.Fatalf("got %v, want a ServerError with status 500", err)
			}
			if serverErr.Message != tc.want {
				t.Fatalf("message is %d bytes, want %d", len(serverErr.Message), len(tc.want))
			}
		})
	}
}

// spec: r1 C6, E2
func TestUnsupportedContentEncoding(t *testing.T) {
	hdr := http.Header{"Content-Encoding": []string{"br"}}
	err := parseHTTPError(&http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader("not-plain-text")),
	})
	var serverErr *ServerError
	if !errors.As(err, &serverErr) || serverErr.Status != http.StatusBadGateway || serverErr.Message != "502" {
		t.Fatalf("parseHTTPError: got %v, want 502 ServerError with status message", err)
	}

	_, err = decompressResponseBody(&http.Response{Header: hdr}, []byte("raw"))
	var protoErr *ProtocolError
	if !errors.As(err, &protoErr) {
		t.Fatalf("decompressResponseBody: got %v, want ProtocolError", err)
	}
}
