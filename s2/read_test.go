package s2

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

func newUnaryTestStreamClient(client *http.Client, maxAttempts int) *StreamClient {
	basin := &BasinClient{
		baseURL:     "http://example.com/v1",
		accessToken: "token",
		httpClient:  client,
		retryConfig: &RetryConfig{MaxAttempts: maxAttempts, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	}
	return basin.Stream("test")
}

func okResponse(req *http.Request, body io.Reader) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(body),
		Header:     make(http.Header),
		Request:    req,
	}
}

func TestUnaryReadWaitExtendsRequestTimeout(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		select {
		case <-time.After(300 * time.Millisecond):
			return okResponse(req, bytes.NewReader(nil)), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	stream := newUnaryTestStreamClient(&http.Client{Transport: rt, Timeout: 100 * time.Millisecond}, 1)

	if _, err := stream.Read(context.Background(), &ReadOptions{Wait: Uint32(1)}); err != nil {
		t.Fatalf("long-poll read failed: %v", err)
	}
}

// Read returns the server's batch unchanged, including command records, the
// tail, and an empty batch.
//
// spec: r1 R3
func TestReadReturnsTheBatchAsSent(t *testing.T) {
	tail := &pb.StreamPosition{SeqNum: 9, Timestamp: 80}
	records := []*pb.SequencedRecord{
		{SeqNum: 7, Timestamp: 70, Headers: []*pb.Header{{Name: []byte("k"), Value: []byte("v")}}, Body: []byte("a")},
		{SeqNum: 8, Timestamp: 75, Headers: []*pb.Header{{Value: []byte("fence")}}, Body: []byte("token")},
	}
	wantRecords := []SequencedRecord{
		{SeqNum: 7, Timestamp: 70, Headers: []Header{{Name: []byte("k"), Value: []byte("v")}}, Body: []byte("a")},
		{SeqNum: 8, Timestamp: 75, Headers: []Header{{Value: []byte("fence")}}, Body: []byte("token")},
	}
	for _, tc := range []struct {
		name  string
		batch *pb.ReadBatch
		want  *ReadBatch
	}{
		{"records and tail", &pb.ReadBatch{Records: records, Tail: tail}, &ReadBatch{Records: wantRecords, Tail: &StreamPosition{SeqNum: 9, Timestamp: 80}}},
		{"records without tail", &pb.ReadBatch{Records: records}, &ReadBatch{Records: wantRecords}},
		{"empty with tail", &pb.ReadBatch{Tail: tail}, &ReadBatch{Tail: &StreamPosition{SeqNum: 9, Timestamp: 80}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := proto.Marshal(tc.batch)
			if err != nil {
				t.Fatal(err)
			}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return okResponse(req, bytes.NewReader(body)), nil
			})
			stream := newUnaryTestStreamClient(&http.Client{Transport: rt}, 1)
			got, err := stream.Read(context.Background(), &ReadOptions{Start: ReadFromSeqNum(7)})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Records) == 0 {
				got.Records = nil
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got records %+v and tail %+v, want %+v and %+v", got.Records, got.Tail, tc.want.Records, tc.want.Tail)
			}
		})
	}
}

func TestUnaryCallRetriesTruncatedResponseBody(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		call func(*StreamClient) error
	}{
		{
			name: "proto",
			call: func(s *StreamClient) error {
				_, err := s.Read(context.Background(), &ReadOptions{Count: Uint64(1)})
				return err
			},
		},
		{
			name: "json",
			body: []byte(`{"tail":{"seq_num":1,"timestamp":2}}`),
			call: func(s *StreamClient) error {
				_, err := s.CheckTail(context.Background())
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return okResponse(req, io.MultiReader(bytes.NewReader([]byte("{")), bodyErrReader{io.ErrUnexpectedEOF})), nil
				}
				return okResponse(req, bytes.NewReader(tt.body)), nil
			})
			stream := newUnaryTestStreamClient(&http.Client{Transport: rt}, 2)

			if err := tt.call(stream); err != nil {
				t.Fatalf("expected retry to succeed, got %v", err)
			}
			if calls != 2 {
				t.Fatalf("expected 2 attempts, got %d", calls)
			}
		})
	}
}

type bodyErrReader struct{ err error }

func (r bodyErrReader) Read([]byte) (int, error) { return 0, r.err }

// stalledBody blocks until its request is canceled.
type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

// spec: r1 T7, T7b
func TestUnaryRequestTimeoutRetriesThenFailsWithTimeoutError(t *testing.T) {
	ctx := context.Background()
	calls := []struct {
		name string
		call func(*Client) error
	}{
		{"read", func(c *Client) error {
			_, err := c.Basin("my-basin").Stream("s").Read(ctx, &ReadOptions{Count: Uint64(1)})
			return err
		}},
		{"check tail", func(c *Client) error {
			_, err := c.Basin("my-basin").Stream("s").CheckTail(ctx)
			return err
		}},
		{"append", func(c *Client) error {
			_, err := c.Basin("my-basin").Stream("s").Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
			return err
		}},
		{"metrics", func(c *Client) error {
			_, err := c.Metrics.Account(ctx, &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
			return err
		}},
	}
	for _, stall := range []string{"response", "body"} {
		for _, tc := range calls {
			t.Run(stall+"/"+tc.name, func(t *testing.T) {
				attempts := 0
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					if stall == "body" {
						return okResponse(req, stalledBody{req.Context()}), nil
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				client := newTestClient(t, &ClientOptions{
					Endpoints:   testEndpoints,
					HTTPClient:  &http.Client{Transport: rt, Timeout: 20 * time.Millisecond},
					RetryConfig: &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
				})

				err := tc.call(client)
				var timeoutErr *TimeoutError
				if !errors.As(err, &timeoutErr) {
					t.Fatalf("expected TimeoutError, got %T: %v", err, err)
				}
				if attempts != 2 {
					t.Fatalf("expected 2 attempts, got %d", attempts)
				}
			})
		}
	}
}

// spec: r1 T7a
func TestUnaryConnectTimeoutIsAConnectError(t *testing.T) {
	dialTimeout := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	for name, dialErr := range map[string]error{
		"dial":       dialTimeout,
		"proxy dial": &net.OpError{Op: "proxyconnect", Net: "tcp", Err: dialTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, dialErr
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:   testEndpoints,
				HTTPClient:  &http.Client{Transport: rt},
				RetryConfig: &RetryConfig{MaxAttempts: 1},
			})
			_, err := client.Basin("my-basin").Stream("s").CheckTail(context.Background())
			var connectErr *ConnectError
			if !errors.As(err, &connectErr) {
				t.Fatalf("expected ConnectError, got %T: %v", err, err)
			}
		})
	}
}

// spec: r1 E7
func TestErrorMessagesNameTheCall(t *testing.T) {
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	})
	ctx := context.Background()
	_, tailErr := client.Basin("my-basin").Stream("s").CheckTail(ctx)
	_, listErr := client.Basins.List(ctx, nil)
	_, invalidErr := client.Basins.Create(ctx, CreateBasinArgs{Basin: "x"})
	for _, tc := range []struct {
		err  error
		want string
	}{
		{tailErr, "check_tail (basin=my-basin, stream=s) after 3 attempts: S2 API error unavailable: try later (HTTP 503)"},
		{listErr, "list_basins after 3 attempts: S2 API error unavailable: try later (HTTP 503)"},
		{invalidErr, "create_basin (basin=x): basin name must be between 8 and 48 characters, got 1"},
	} {
		if tc.err == nil || tc.err.Error() != tc.want {
			t.Errorf("got %v, want %q", tc.err, tc.want)
		}
	}
}

// Every error from a read-only call has no side effects (spec Terms).
func TestReadOnlyCallErrorsHaveNoSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		fail    func(cancel context.CancelFunc, req *http.Request) (*http.Response, error)
		want    S2Error
	}{
		{"server", 0, func(context.CancelFunc, *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
		}, &ServerError{}},
		{"connection lost", 0, func(context.CancelFunc, *http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		}, &ConnectionLostError{}},
		{"timeout", 20 * time.Millisecond, func(_ context.CancelFunc, req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, &TimeoutError{}},
		{"protocol", 0, func(_ context.CancelFunc, req *http.Request) (*http.Response, error) {
			return okResponse(req, bytes.NewReader([]byte{0xFF, 0xFF})), nil
		}, &ProtocolError{}},
		{"aborted", 0, func(cancel context.CancelFunc, req *http.Request) (*http.Response, error) {
			cancel()
			return nil, req.Context().Err()
		}, &AbortedError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := func(do func(context.Context, *StreamClient) error) error {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) { return tc.fail(cancel, req) })
				client := newTestClient(t, &ClientOptions{
					Endpoints:   testEndpoints,
					HTTPClient:  &http.Client{Transport: rt, Timeout: tc.timeout},
					RetryConfig: &RetryConfig{MaxAttempts: 1},
				})
				return do(ctx, client.Basin("my-basin").Stream("s"))
			}
			readErr := call(func(ctx context.Context, s *StreamClient) error {
				_, err := s.Read(ctx, &ReadOptions{Count: Uint64(1)})
				return err
			})
			appendErr := call(func(ctx context.Context, s *StreamClient) error {
				_, err := s.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
				return err
			})
			for _, err := range []error{readErr, appendErr} {
				if reflect.TypeOf(err) != reflect.TypeOf(tc.want) {
					t.Fatalf("expected %T, got %T: %v", tc.want, err, err)
				}
			}
			// The same error may have had side effects on a call that has any.
			if !hasNoSideEffects(readErr) || hasNoSideEffects(appendErr) {
				t.Fatalf("HasNoSideEffects: read %v (want true), append %v (want false)", hasNoSideEffects(readErr), hasNoSideEffects(appendErr))
			}
		})
	}
}

// spec: r1 T7a
func TestUnaryTLSFailureIsAConnectError(t *testing.T) {
	// The client doesn't trust the test server's certificate.
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached the server")
	}))
	defer server.Close()
	client := newTestClient(t, &ClientOptions{
		Endpoints:   &Endpoints{Account: server.URL, Basin: server.URL},
		RetryConfig: &RetryConfig{MaxAttempts: 1},
	})
	_, err := client.Basin("my-basin").Stream("s").Append(context.Background(), &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	var connectErr *ConnectError
	if !errors.As(err, &connectErr) || !hasNoSideEffects(err) {
		t.Fatalf("expected a side-effect-free ConnectError, got %T: %v", err, err)
	}
}

// The final attempt error inside an IndefiniteAppendError names the call too
// (spec E7).
func TestIndefiniteAppendFinalErrorNamesTheCall(t *testing.T) {
	attempts := 0
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		}
		return jsonResponse(http.StatusForbidden, "", `{"code":"permission_denied","message":"no"}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	})
	_, err := client.Basin("my-basin").Stream("s").Append(context.Background(), &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	var indefinite *IndefiniteAppendError
	if !errors.As(err, &indefinite) {
		t.Fatalf("expected IndefiniteAppendError, got %T: %v", err, err)
	}
	want := "append (basin=my-basin, stream=s) after 2 attempts: S2 API error permission_denied: no (HTTP 403)"
	if got := indefinite.RootCause().Error(); got != want {
		t.Fatalf("root cause: got %q, want %q", got, want)
	}
}

// A TLS record error after the request was sent (e.g. reading the response)
// is not a connect failure.
func TestUnaryTLSErrorAfterSendIsNotAConnectError(t *testing.T) {
	attempts := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body) // request fully sent
		}
		return nil, tls.RecordHeaderError{Msg: "oversized record received with length 20000"}
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects},
	})
	_, err := client.Basin("my-basin").Stream("s").Append(context.Background(), &AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	var lost *ConnectionLostError
	if !errors.As(err, &lost) || attempts != 1 {
		t.Fatalf("expected one attempt failing with ConnectionLostError, got %d attempts and %T: %v", attempts, err, err)
	}
}

// Records keep their exact bytes and header order from append through both
// a unary read and a read session.
//
// spec: r1 C5, D1
func TestRecordsRoundTripUnchangedOnEveryTransport(t *testing.T) {
	var mu sync.Mutex
	var stored []*pb.SequencedRecord
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodPost {
			data, _ := io.ReadAll(req.Body)
			var input pb.AppendInput
			if err := proto.Unmarshal(data, &input); err != nil {
				t.Errorf("decode append: %v", err)
			}
			for _, r := range input.Records {
				stored = append(stored, &pb.SequencedRecord{
					SeqNum: uint64(len(stored)), Timestamp: r.GetTimestamp(), Headers: r.Headers, Body: r.Body,
				})
			}
			end := &pb.StreamPosition{SeqNum: uint64(len(stored)), Timestamp: 9}
			ack, _ := proto.Marshal(&pb.AppendAck{Start: &pb.StreamPosition{}, End: end, Tail: end})
			return okResponse(req, bytes.NewReader(ack)), nil
		}
		batch, _ := proto.Marshal(&pb.ReadBatch{Records: stored})
		if req.Header.Get("Content-Type") == "s2s/proto" {
			batch = internalframing.CreateFrame(batch, false, internalframing.CompressionNone)
		}
		return okResponse(req, bytes.NewReader(batch)), nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, HTTPClient: &http.Client{Transport: rt}})
	client.streamingClient = &http.Client{Transport: rt}
	stream := client.Basin("my-basin").Stream("s")
	ctx := context.Background()

	want := []SequencedRecord{
		{
			SeqNum: 0, Timestamp: 7, Body: []byte{0x00, 0xff, 0xfe},
			Headers: []Header{
				{Name: []byte("k"), Value: []byte{0xff}},
				{Name: []byte{0xc3, 0x28}, Value: []byte{}},
				{Name: []byte("k"), Value: []byte("second")},
			},
		},
		{SeqNum: 1, Timestamp: 8, Headers: []Header{}, Body: []byte{}},
	}
	input := &AppendInput{}
	for _, r := range want {
		input.Records = append(input.Records, AppendRecord{Timestamp: Uint64(r.Timestamp), Headers: r.Headers, Body: r.Body})
	}
	if _, err := stream.Append(ctx, input); err != nil {
		t.Fatalf("append: %v", err)
	}

	batch, err := stream.Read(ctx, &ReadOptions{Start: ReadFromSeqNum(0)})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	assertSameRecords(t, "read", batch.Records, want)

	session, err := stream.ReadSession(ctx, &ReadOptions{Start: ReadFromSeqNum(0), Count: Uint64(uint64(len(want)))})
	if err != nil {
		t.Fatalf("open read session: %v", err)
	}
	var got []SequencedRecord
	for session.Next() {
		got = append(got, session.Record())
	}
	if err := session.Err(); err != nil {
		t.Fatalf("read session: %v", err)
	}
	_ = session.Close()
	assertSameRecords(t, "read session", got, want)
}

func assertSameRecords(t *testing.T, call string, got, want []SequencedRecord) {
	t.Helper()
	same := len(got) == len(want)
	for i := 0; same && i < len(got); i++ {
		g, w := got[i], want[i]
		same = g.SeqNum == w.SeqNum && g.Timestamp == w.Timestamp && bytes.Equal(g.Body, w.Body) && len(g.Headers) == len(w.Headers)
		for j := 0; same && j < len(g.Headers); j++ {
			same = bytes.Equal(g.Headers[j].Name, w.Headers[j].Name) && bytes.Equal(g.Headers[j].Value, w.Headers[j].Value)
		}
	}
	if !same {
		t.Fatalf("%s returned %+v, want %+v", call, got, want)
	}
}

// spec: r1 R1
func TestReadSendsOnlyTheChosenStart(t *testing.T) {
	for _, tc := range []struct {
		start ReadStart
		query string
	}{
		{ReadStart{}, ""},
		{ReadFromSeqNum(5), "seq_num=5"},
		{ReadFromTimestamp(6), "timestamp=6"},
		{ReadFromTailOffset(7), "tail_offset=7"},
	} {
		var query string
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			query = req.URL.RawQuery
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		})
		stream := newTestStreamClientWithTransport(rt)
		if _, err := stream.Read(context.Background(), &ReadOptions{Start: tc.start}); err != nil {
			t.Fatal(err)
		}
		if query != tc.query {
			t.Errorf("start %+v: got query %q, want %q", tc.start, query, tc.query)
		}
	}
}

// CheckTail rejects 204 No Content and responses missing required tail fields
// with ProtocolError rather than returning a fabricated zero position.
//
// spec: r1 R4
func TestCheckTailRejectsMalformedOrEmptyResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"204 no content", http.StatusNoContent, ""},
		{"empty object", http.StatusOK, `{}`},
		{"null tail", http.StatusOK, `{"tail":null}`},
		{"missing timestamp", http.StatusOK, `{"tail":{"seq_num":1}}`},
		{"missing seq_num", http.StatusOK, `{"tail":{"timestamp":1}}`},
		{"wrong case keys", http.StatusOK, `{"TAIL":{"seq_num":1,"timestamp":2}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    req,
				}, nil
			})
			stream := newTestStreamClientWithTransport(rt)
			_, err := stream.CheckTail(context.Background())
			var protoErr *ProtocolError
			if !errors.As(err, &protoErr) {
				t.Fatalf("got %T (%v), want ProtocolError", err, err)
			}
		})
	}
}
