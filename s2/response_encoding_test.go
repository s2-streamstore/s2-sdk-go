package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// deniedCode is the error code the test server sends.
const deniedCode = "permission_denied"

// Every call advertises only the configured encoding, and a response or
// session frame in any other encoding is rejected. The server here always
// answers in gzip.
//
// spec: r1 C6
func TestResponsesUseOnlyTheConfiguredEncoding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		compression CompressionType
		accepted    bool
	}{
		{"gzip", CompressionGzip, true},
		{"none", CompressionNone, false},
		{"zstd", CompressionZstd, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			newClient := func(t *testing.T, respond func(*http.Request) *http.Response) *Client {
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if got, want := req.Header.Values("Accept-Encoding"), tc.compression.AcceptEncoding(); len(got) != 1 || got[0] != want {
						t.Errorf("got Accept-Encoding %q, want %q", got, want)
					}
					return respond(req), nil
				})
				client := newTestClient(t, &ClientOptions{
					Endpoints:   testEndpoints,
					Compression: tc.compression,
					RetryConfig: &RetryConfig{MaxAttempts: new(1)},
				})
				client.httpClient = &http.Client{Transport: rt}
				client.streamingClient = &http.Client{Transport: rt}
				return client
			}
			newStream := func(t *testing.T, respond func(*http.Request) *http.Response) *StreamClient {
				return newClient(t, respond).Basin("my-basin").Stream("s")
			}
			expectProtocolError := func(t *testing.T, err error) {
				t.Helper()
				if !errors.As(err, new(*ProtocolError)) {
					t.Fatalf("got %v, want ProtocolError", err)
				}
			}

			t.Run("unary", func(t *testing.T) {
				stream := newStream(t, func(req *http.Request) *http.Response {
					return gzipResponse(t, req, http.StatusOK, `{"tail":{"seq_num":42,"timestamp":7}}`)
				})
				tail, err := stream.CheckTail(ctx)
				if !tc.accepted {
					expectProtocolError(t, err)
					return
				}
				if err != nil || tail.SeqNum != 42 {
					t.Fatalf("got %v, %v, want tail 42", tail, err)
				}
			})

			t.Run("unary without a response body", func(t *testing.T) {
				stream := newStream(t, func(req *http.Request) *http.Response {
					return gzipResponse(t, req, http.StatusAccepted, `{}`)
				})
				err := stream.basinClient.Streams.Delete(ctx, "s")
				if !tc.accepted {
					expectProtocolError(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			})

			t.Run("unary protobuf", func(t *testing.T) {
				ack, err := proto.Marshal(&pb.AppendAck{
					Start: &pb.StreamPosition{SeqNum: 0},
					End:   &pb.StreamPosition{SeqNum: 1},
					Tail:  &pb.StreamPosition{SeqNum: 1},
				})
				if err != nil {
					t.Fatal(err)
				}
				stream := newStream(t, func(req *http.Request) *http.Response {
					resp := gzipResponse(t, req, http.StatusOK, string(ack))
					resp.Header.Set("Content-Type", "application/protobuf")
					return resp
				})
				got, err := stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
				if !tc.accepted {
					expectProtocolError(t, err)
					return
				}
				if err != nil || got.End.SeqNum != 1 {
					t.Fatalf("got %v, %v, want an ack ending at 1", got, err)
				}
			})

			t.Run("metrics", func(t *testing.T) {
				client := newClient(t, func(req *http.Request) *http.Response {
					return gzipResponse(t, req, http.StatusOK, `{"values":[]}`)
				})
				_, err := client.Metrics.Account(ctx, &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
				if !tc.accepted {
					expectProtocolError(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			})

			t.Run("unary error", func(t *testing.T) {
				stream := newStream(t, func(req *http.Request) *http.Response {
					return gzipResponse(t, req, http.StatusForbidden, `{"code":"permission_denied","message":"no"}`)
				})
				_, err := stream.CheckTail(ctx)
				// A body in an unadvertised encoding is unreadable, so the
				// error has only its status (spec E2).
				wantCode := ""
				if tc.accepted {
					wantCode = deniedCode
				}
				var serverErr *ServerError
				if !errors.As(err, &serverErr) || serverErr.Status != http.StatusForbidden || serverErr.Code != wantCode {
					t.Fatalf("got %v, want a ServerError with status 403 and code %q", err, wantCode)
				}
			})

			t.Run("redirect", func(t *testing.T) {
				// S2 never redirects, so userAgentRoundTripper fails a 3xx
				// itself, knowing only the request's Accept-Encoding.
				client := newClient(t, func(req *http.Request) *http.Response {
					return gzipResponse(t, req, http.StatusTemporaryRedirect, `{"code":"permission_denied","message":"no"}`)
				})
				client.streamingClient = &http.Client{Transport: userAgentRoundTripper{base: client.streamingClient.Transport}}
				err := readOne(ctx, client.Basin("my-basin").Stream("s"))
				wantCode := ""
				if tc.accepted {
					wantCode = deniedCode
				}
				var serverErr *ServerError
				if !errors.As(err, &serverErr) || serverErr.Status != http.StatusTemporaryRedirect || serverErr.Code != wantCode {
					t.Fatalf("got %v, want a ServerError with status 307 and code %q", err, wantCode)
				}
			})

			t.Run("read session", func(t *testing.T) {
				batch, err := proto.Marshal(&pb.ReadBatch{
					Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("x")}},
					Tail:    &pb.StreamPosition{SeqNum: 1},
				})
				if err != nil {
					t.Fatal(err)
				}
				stream := newStream(t, func(req *http.Request) *http.Response {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(gzipFrame(t, batch))), Request: req}
				})
				session, err := stream.ReadSession(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				got := session.Next()
				if !tc.accepted {
					if got {
						t.Fatal("unexpected record")
					}
					expectProtocolError(t, session.Err())
					return
				}
				if !got || string(session.Record().Body) != "x" {
					t.Fatalf("got %v, %v, want record x", got, session.Err())
				}
			})

			t.Run("append session", func(t *testing.T) {
				ack, err := proto.Marshal(&pb.AppendAck{
					Start: &pb.StreamPosition{SeqNum: 0},
					End:   &pb.StreamPosition{SeqNum: 1},
					Tail:  &pb.StreamPosition{SeqNum: 1},
				})
				if err != nil {
					t.Fatal(err)
				}
				// Runs after the deferred session.Close, which ends the request.
				var server sync.WaitGroup
				t.Cleanup(server.Wait)
				stream := newStream(t, func(req *http.Request) *http.Response {
					body, writer := io.Pipe()
					server.Go(func() {
						// Ack the batch once it arrives.
						if _, err := internalframing.NewFrameReader(req.Body).ReadFrame(); err != nil {
							_ = writer.CloseWithError(err)
							return
						}
						_, _ = writer.Write(gzipFrame(t, ack))
						_, _ = io.Copy(io.Discard, req.Body)
						<-req.Context().Done()
						_ = writer.CloseWithError(req.Context().Err())
					})
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}
				})
				session, err := stream.AppendSession(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
				if err != nil {
					t.Fatal(err)
				}
				got, err := ticket.Ack(ctx)
				if !tc.accepted {
					expectProtocolError(t, err)
					return
				}
				if err != nil || got.End.SeqNum != 1 {
					t.Fatalf("got %v, %v, want an ack ending at 1", got, err)
				}
			})
		})
	}
}

// gzipResponse returns a JSON response with a gzip-encoded body.
func gzipResponse(t *testing.T, req *http.Request, status int, body string) *http.Response {
	t.Helper()
	compressed, err := internalframing.Compress([]byte(body), internalframing.CompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(compressed)), Request: req}
}

// gzipFrame returns a regular s2s frame with a gzip-compressed payload,
// however small. CreateFrame leaves payloads under 1 KiB uncompressed.
func gzipFrame(t *testing.T, payload []byte) []byte {
	t.Helper()
	compressed, err := internalframing.Compress(payload, internalframing.CompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	frame := internalframing.CreateFrame(compressed, false, internalframing.CompressionNone)
	frame[3] |= byte(internalframing.CompressionGzip) << 5 // flag bits 6-5 hold the compression
	return frame
}
