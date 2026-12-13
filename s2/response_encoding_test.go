package s2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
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

// Unary 2xx responses reject 0-byte zstd bodies, zstd windows above 8 MiB,
// and wire or decompressed bodies larger than 8 MiB with ProtocolError on the
// first attempt.
//
// spec: r1 C6, T9
func TestUnaryResponseBoundsAndEmptyZstd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	newUnaryClient := func(t *testing.T, compression CompressionType, respond func(*http.Request) *http.Response) (*Client, *atomic.Int32) {
		t.Helper()
		var attempts atomic.Int32
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return respond(req), nil
		})
		client := newTestClient(t, &ClientOptions{
			Endpoints:   testEndpoints,
			Compression: compression,
			RetryConfig: &RetryConfig{
				MaxAttempts:  new(2),
				MinBaseDelay: new(time.Millisecond),
				MaxBaseDelay: new(time.Millisecond),
			},
			HTTPClient: &http.Client{Transport: rt},
		})
		return client, &attempts
	}

	t.Run("0-byte zstd unary Read fails while valid empty zstd frame succeeds", func(t *testing.T) {
		client, attempts := newUnaryClient(t, CompressionZstd, func(req *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/protobuf"}, "Content-Encoding": {"zstd"}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    req,
			}
		})
		defer client.Close()

		_, err := client.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
		if !errors.As(err, new(*ProtocolError)) || attempts.Load() != 1 {
			t.Fatalf("0-byte zstd Read: attempts=%d err=%v, want 1 attempt with ProtocolError", attempts.Load(), err)
		}

		validEmpty, err := internalframing.Compress(nil, internalframing.CompressionZstd)
		if err != nil {
			t.Fatal(err)
		}
		okClient, _ := newUnaryClient(t, CompressionZstd, func(req *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/protobuf"}, "Content-Encoding": {"zstd"}},
				Body:       io.NopCloser(bytes.NewReader(validEmpty)),
				Request:    req,
			}
		})
		defer okClient.Close()

		batch, err := okClient.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
		if err != nil || len(batch.Records) != 0 || batch.Tail != nil {
			t.Fatalf("valid empty zstd Read: got %+v, %v, want empty batch", batch, err)
		}
	})

	t.Run("zstd window above 8 MiB fails on unary Read", func(t *testing.T) {
		validBatch, err := proto.Marshal(&pb.ReadBatch{
			Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		encodeWindow := func(windowSize int) []byte {
			var buf bytes.Buffer
			enc, err := zstd.NewWriter(&buf, zstd.WithWindowSize(windowSize))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := enc.Write(validBatch); err != nil {
				t.Fatal(err)
			}
			if err := enc.Flush(); err != nil {
				t.Fatal(err)
			}
			if err := enc.Close(); err != nil {
				t.Fatal(err)
			}
			return buf.Bytes()
		}

		// 8 MiB window succeeds with the exact record; 16 MiB window fails with ProtocolError.
		okBody := encodeWindow(8 << 20)
		okClient, _ := newUnaryClient(t, CompressionZstd, func(req *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/protobuf"}, "Content-Encoding": {"zstd"}},
				Body:       io.NopCloser(bytes.NewReader(okBody)),
				Request:    req,
			}
		})
		defer okClient.Close()
		batch, err := okClient.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
		if err != nil || len(batch.Records) != 1 || string(batch.Records[0].Body) != "ok" {
			t.Fatalf("8 MiB window Read: got %+v, %v, want 1 record \"ok\"", batch, err)
		}

		overBody := encodeWindow(16 << 20)
		client, attempts := newUnaryClient(t, CompressionZstd, func(req *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/protobuf"}, "Content-Encoding": {"zstd"}},
				Body:       io.NopCloser(bytes.NewReader(overBody)),
				Request:    req,
			}
		})
		defer client.Close()

		_, err = client.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
		if !errors.As(err, new(*ProtocolError)) || attempts.Load() != 1 {
			t.Fatalf("16 MiB window Read: attempts=%d err=%v, want 1 attempt with ProtocolError", attempts.Load(), err)
		}
	})

	t.Run("oversized wire body fails across JSON, proto and metrics calls", func(t *testing.T) {
		// Each oversized body is valid JSON or protobuf so that only the 8 MiB
		// wire cap rejects it.
		tailPrefix := `{"tail":{"seq_num":7,"timestamp":9}}`
		oversizedTail := []byte(tailPrefix + strings.Repeat(" ", maxUnaryResponseBytes+1-len(tailPrefix)))
		metricsPrefix := `{"values":[]}`
		oversizedMetrics := []byte(metricsPrefix + strings.Repeat(" ", maxUnaryResponseBytes+1-len(metricsPrefix)))
		oversizedProto, err := proto.Marshal(&pb.ReadBatch{
			Records: []*pb.SequencedRecord{{SeqNum: 0, Body: make([]byte, maxUnaryResponseBytes)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name string
			body []byte
			call func(*Client) error
		}{
			{
				name: "json",
				body: oversizedTail,
				call: func(c *Client) error {
					_, err := c.Basin("my-basin").Stream("s").CheckTail(ctx)
					return err
				},
			},
			{
				name: "proto",
				body: oversizedProto,
				call: func(c *Client) error {
					_, err := c.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
					return err
				},
			},
			{
				name: "metrics",
				body: oversizedMetrics,
				call: func(c *Client) error {
					_, err := c.Metrics.Account(ctx, &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
					return err
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client, attempts := newUnaryClient(t, CompressionNone, func(req *http.Request) *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(bytes.NewReader(tc.body)),
						Request:    req,
					}
				})
				defer client.Close()

				if err := tc.call(client); !errors.As(err, new(*ProtocolError)) || attempts.Load() != 1 {
					t.Fatalf("oversized wire %s: attempts=%d err=%v, want 1 attempt with ProtocolError", tc.name, attempts.Load(), err)
				}
			})
		}

		// Exact 8 MiB uncompressed JSON response still succeeds.
		exactJSON := tailPrefix + strings.Repeat(" ", maxUnaryResponseBytes-len(tailPrefix))
		client, _ := newUnaryClient(t, CompressionNone, func(req *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(exactJSON)),
				Request:    req,
			}
		})
		defer client.Close()

		tail, err := client.Basin("my-basin").Stream("s").CheckTail(ctx)
		if err != nil || tail.SeqNum != 7 || tail.Timestamp != 9 {
			t.Fatalf("exact 8 MiB CheckTail: got %+v, %v, want {7 9}", tail, err)
		}
	})

	t.Run("oversized decompressed body fails for gzip and zstd", func(t *testing.T) {
		// Valid protobuf whose wire size is small when compressed, so only the
		// 8 MiB decompressed cap rejects it.
		overPayload, err := proto.Marshal(&pb.ReadBatch{
			Records: []*pb.SequencedRecord{{SeqNum: 0, Body: make([]byte, maxUnaryResponseBytes)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, comp := range []CompressionType{CompressionGzip, CompressionZstd} {
			t.Run(comp.ContentEncoding(), func(t *testing.T) {
				compressed, err := internalframing.Compress(overPayload, comp)
				if err != nil {
					t.Fatal(err)
				}
				client, attempts := newUnaryClient(t, comp, func(req *http.Request) *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/protobuf"}, "Content-Encoding": {comp.ContentEncoding()}},
						Body:       io.NopCloser(bytes.NewReader(compressed)),
						Request:    req,
					}
				})
				defer client.Close()

				_, err = client.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
				if !errors.As(err, new(*ProtocolError)) || attempts.Load() != 1 {
					t.Fatalf("oversized %s Read: attempts=%d err=%v, want 1 attempt with ProtocolError", comp.ContentEncoding(), attempts.Load(), err)
				}
			})
		}
	})
}

// Streaming 200 OK responses use per-frame compression rather than HTTP
// Content-Encoding: absent or identity headers succeed, while any other
// Content-Encoding fails with ProtocolError on the first attempt under every
// compression setting.
//
// spec: r1 C6, T9
func TestSession200ResponseContentEncoding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	batchBytes, err := proto.Marshal(&pb.ReadBatch{
		Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("x")}},
		Tail:    &pb.StreamPosition{SeqNum: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	readFrame := internalframing.CreateFrame(batchBytes, false, internalframing.CompressionNone)

	ackBytes, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: 0},
		End:   &pb.StreamPosition{SeqNum: 1},
		Tail:  &pb.StreamPosition{SeqNum: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	ackFrame := internalframing.CreateFrame(ackBytes, false, internalframing.CompressionNone)

	encodingCases := []struct {
		name     string
		values   []string
		accepted bool
	}{
		{name: "absent", accepted: true},
		{name: "identity", values: []string{"identity"}, accepted: true},
		{name: "identity with spaces and caps", values: []string{" IDENTITY "}, accepted: true},
		{name: "gzip", values: []string{"gzip"}, accepted: false},
		{name: "zstd", values: []string{"zstd"}, accepted: false},
		{name: "br", values: []string{"br"}, accepted: false},
		{name: "multiple headers", values: []string{"identity", "gzip"}, accepted: false},
	}

	for _, comp := range []CompressionType{CompressionNone, CompressionGzip, CompressionZstd} {
		t.Run(comp.AcceptEncoding(), func(t *testing.T) {
			for _, tc := range encodingCases {
				t.Run(tc.name, func(t *testing.T) {
					makeHeader := func() http.Header {
						h := http.Header{"Content-Type": {"s2s/proto"}}
						for _, v := range tc.values {
							h.Add("Content-Encoding", v)
						}
						return h
					}
					newStream := func(t *testing.T, respond func(*http.Request) *http.Response) (*StreamClient, *atomic.Int32) {
						t.Helper()
						var attempts atomic.Int32
						rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
							attempts.Add(1)
							return respond(req), nil
						})
						client := newTestClient(t, &ClientOptions{
							Endpoints:   testEndpoints,
							Compression: comp,
							RetryConfig: &RetryConfig{
								MaxAttempts:  new(3),
								MinBaseDelay: new(time.Millisecond),
								MaxBaseDelay: new(time.Millisecond),
							},
						})
						client.streamingClient = &http.Client{Transport: rt}
						t.Cleanup(func() { _ = client.Close() })
						return client.Basin("my-basin").Stream("s"), &attempts
					}

					t.Run("read session", func(t *testing.T) {
						stream, attempts := newStream(t, func(req *http.Request) *http.Response {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     makeHeader(),
								Body:       io.NopCloser(bytes.NewReader(readFrame)),
								Request:    req,
							}
						})
						session, err := stream.ReadSession(ctx, &ReadOptions{Count: new(uint64(1))})
						if err != nil {
							t.Fatal(err)
						}
						defer session.Close()

						got := session.Next()
						if !tc.accepted {
							if got {
								t.Fatal("unexpected record")
							}
							if !errors.As(session.Err(), new(*ProtocolError)) || attempts.Load() != 1 {
								t.Fatalf("read session: attempts=%d err=%v, want 1 attempt with ProtocolError", attempts.Load(), session.Err())
							}
							return
						}
						if !got || session.Record().SeqNum != 0 || string(session.Record().Body) != "x" {
							t.Fatalf("read session: got=%v rec=%+v err=%v, want record 0 %q", got, session.Record(), session.Err(), "x")
						}
						if session.Next() || session.Err() != nil || attempts.Load() != 1 {
							t.Fatalf("read session end: attempts=%d err=%v, want 1 attempt and clean end", attempts.Load(), session.Err())
						}
					})

					t.Run("append session", func(t *testing.T) {
						var server sync.WaitGroup
						t.Cleanup(server.Wait)
						stream, attempts := newStream(t, func(req *http.Request) *http.Response {
							// Read the submitted frame before replying so the batch is
							// sent and receives the attempt's ProtocolError directly.
							if _, err := internalframing.NewFrameReader(req.Body).ReadFrame(); err != nil {
								return &http.Response{
									StatusCode: http.StatusInternalServerError,
									Header:     make(http.Header),
									Body:       io.NopCloser(strings.NewReader(err.Error())),
									Request:    req,
								}
							}
							body, writer := io.Pipe()
							server.Go(func() {
								stop := context.AfterFunc(req.Context(), func() {
									_ = writer.CloseWithError(req.Context().Err())
								})
								defer stop()
								_, _ = writer.Write(ackFrame)
								_, _ = io.Copy(io.Discard, req.Body)
								<-req.Context().Done()
								_ = writer.CloseWithError(req.Context().Err())
							})
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     makeHeader(),
								Body:       body,
								Request:    req,
							}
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
						got, ackErr := ticket.Ack(ctx)
						closeErr := session.Close()
						if !tc.accepted {
							if !errors.As(ackErr, new(*ProtocolError)) || !errors.As(closeErr, new(*ProtocolError)) || attempts.Load() != 1 {
								t.Fatalf("append session: attempts=%d ackErr=%v closeErr=%v, want 1 attempt with ProtocolError", attempts.Load(), ackErr, closeErr)
							}
							return
						}
						if ackErr != nil || closeErr != nil || got.Start.SeqNum != 0 || got.End.SeqNum != 1 || got.Tail.SeqNum != 1 || attempts.Load() != 1 {
							t.Fatalf("append session: attempts=%d got=%+v ackErr=%v closeErr=%v, want 1 attempt with ack [0,1)/1 and clean close", attempts.Load(), got, ackErr, closeErr)
						}
					})
				})
			}
		})
	}
}
