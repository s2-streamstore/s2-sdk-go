package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"google.golang.org/protobuf/proto"
)

const testStreamConfigHeader = `{"delete_on_empty":{"min_age_secs":300},"retention_policy":{"age":3600}}`

func testStreamConfig() *StreamConfig {
	return &StreamConfig{
		RetentionPolicy: &RetentionPolicy{Age: new(uint64(3600))},
		DeleteOnEmpty:   &DeleteOnEmptyConfig{MinAgeSecs: new(uint64(300))},
	}
}

func TestReadSessionStreamConfigAcrossAttempts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *StreamConfig
		header string
	}{
		{name: "config", config: testStreamConfig(), header: testStreamConfigHeader},
		{name: "empty config", config: &StreamConfig{}, header: "{}"},
		{name: "no config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan *http.Request, 2)
			attempts := 0
			recordFrame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}})
			neverFail := make(chan struct{})
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests <- req
				attempts++
				if attempts == 1 {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(bytes.NewReader(nil)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       newFailingReadBody(recordFrame, neverFail),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})
			stream := newFrameServedStreamClient(rt)
			stream.streamConfig = tc.config
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			session, err := stream.ReadSession(ctx, nil)
			if err != nil {
				t.Fatalf("read session: %v", err)
			}
			defer session.Close()
			if !session.Next() {
				t.Fatalf("expected record on attempt 2, err=%v", session.Err())
			}
			session.Close()
			if ctx.Err() != nil {
				t.Fatal("read session timed out")
			}
			if len(requests) != 2 {
				t.Fatalf("expected two requests, got %d", len(requests))
			}
			for attempt := 1; attempt <= 2; attempt++ {
				req := <-requests
				if got := req.Header.Get(s2StreamConfigHeader); got != tc.header {
					t.Errorf("attempt %d: expected stream config header %q, got %q", attempt, tc.header, got)
				}
				_, present := req.Header[http.CanonicalHeaderKey(s2StreamConfigHeader)]
				if present != (tc.header != "") {
					t.Errorf("attempt %d: unexpected stream config header presence: %t", attempt, present)
				}
				if req.URL.RawQuery != "" {
					t.Errorf("attempt %d: unexpected query parameters %q", attempt, req.URL.RawQuery)
				}
			}
		})
	}
}

func TestStreamConfigSnapshotAcrossRetries(t *testing.T) {
	const opAppend, opRead = "append", "read"
	for _, operation := range []string{opAppend, opRead, "read session", "append session"} {
		t.Run(operation, func(t *testing.T) {
			config := &StreamConfig{
				DeleteOnEmpty:   &DeleteOnEmptyConfig{MinAgeSecs: new(uint64(300))},
				RetentionPolicy: &RetentionPolicy{Age: new(uint64(3600))},
				StorageClass:    new("express"),
				Timestamping: &TimestampingConfig{
					Mode:     new(TimestampingModeClientPrefer),
					Uncapped: new(false),
				},
			}
			const expectedHeader = `{"delete_on_empty":{"min_age_secs":300},"retention_policy":{"age":3600},"storage_class":"express","timestamping":{"mode":"client-prefer","uncapped":false}}`
			headers := make(chan string, 2)
			attempts := 0
			recordFrame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}})
			neverFail := make(chan struct{})
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				headers <- req.Header.Get(s2StreamConfigHeader)
				attempts++
				if attempts == 1 {
					*config.DeleteOnEmpty.MinAgeSecs = 600
					*config.RetentionPolicy.Age = 7200
					*config.StorageClass = "standard"
					*config.Timestamping.Mode = TimestampingModeArrival
					*config.Timestamping.Uncapped = true
					config.DeleteOnEmpty.MinAgeSecs = nil
					config.RetentionPolicy.Age = nil
					config.Timestamping.Mode = nil
					config.Timestamping.Uncapped = nil
					*config = StreamConfig{}
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(bytes.NewReader(nil)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				status := http.StatusOK
				respBody := io.NopCloser(bytes.NewReader(oneRecordAckBody(t)))
				switch operation {
				case opRead:
					respBody = io.NopCloser(bytes.NewReader(nil))
				case "append session":
					status = http.StatusInternalServerError
				case "read session":
					respBody = newFailingReadBody(recordFrame, neverFail)
				}
				return &http.Response{
					StatusCode: status,
					Body:       respBody,
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})
			stream, err := newTestStreamClientWithTransport(rt).basinClient.StreamWithOptions("test", &StreamOptions{StreamConfig: config})
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			stream.basinClient.retryConfig = &RetryConfig{
				MaxAttempts:       new(2),
				MinBaseDelay:      new(time.Millisecond),
				MaxBaseDelay:      new(time.Millisecond),
				AppendRetryPolicy: AppendRetryPolicyAll,
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			switch operation {
			case opAppend:
				if _, err := stream.Append(ctx, &AppendInput{
					Records: []AppendRecord{{Body: []byte("hello")}},
				}); err != nil {
					t.Fatalf("append failed: %v", err)
				}
			case opRead:
				if _, err := stream.Read(ctx, nil); err != nil {
					t.Fatalf("read failed: %v", err)
				}
			case "append session":
				session, err := stream.AppendSession(ctx, nil)
				if err != nil {
					t.Fatalf("append session: %v", err)
				}
				defer session.Close()
				future, err := session.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("hello")}}})
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				ticket, err := future.Wait(ctx)
				if err != nil {
					t.Fatalf("submit wait: %v", err)
				}
				if _, err := ticket.Ack(ctx); err == nil {
					t.Fatal("expected append session to fail after exhausting attempts")
				}
			case "read session":
				session, err := stream.ReadSession(ctx, nil)
				if err != nil {
					t.Fatalf("read session: %v", err)
				}
				defer session.Close()
				if !session.Next() {
					t.Fatalf("expected record on attempt 2, err=%v", session.Err())
				}
				session.Close()
			}
			if ctx.Err() != nil {
				t.Fatal("operation timed out")
			}
			if len(headers) != 2 {
				t.Fatalf("expected two requests, got %d", len(headers))
			}
			for attempt := 1; attempt <= 2; attempt++ {
				if got := <-headers; got != expectedHeader {
					t.Errorf("attempt %d: expected stream config header %q, got %q", attempt, expectedHeader, got)
				}
			}
		})
	}
}

func TestAppendWithoutStreamConfigOmitsHeader(t *testing.T) {
	rt := &streamConfigHeaderRoundTripper{response: oneRecordAck()}
	stream := newTestStreamClientWithTransport(rt)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := stream.Append(ctx, &AppendInput{
		Records: []AppendRecord{{Body: []byte("hello")}},
	})
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}

	if rt.present {
		t.Fatalf("expected no stream config header, got %q", rt.header)
	}
}

type streamConfigHeaderRoundTripper struct {
	header   string
	present  bool
	headerCh chan string
	response proto.Message
}

func (r *streamConfigHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.header = req.Header.Get(s2StreamConfigHeader)
	_, r.present = req.Header[http.CanonicalHeaderKey(s2StreamConfigHeader)]
	if r.headerCh != nil {
		select {
		case r.headerCh <- r.header:
		default:
		}
	}

	body := io.NopCloser(bytes.NewReader(nil))
	if r.response != nil {
		data, err := proto.Marshal(r.response)
		if err != nil {
			return nil, err
		}
		body = io.NopCloser(bytes.NewReader(data))
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       body,
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func newTestStreamClientWithTransport(rt http.RoundTripper) *StreamClient {
	httpClient := &http.Client{Transport: rt}
	basin := &BasinClient{
		baseURL:     "http://example.com/v1",
		accessToken: newSecret("token"),
		httpClient:  httpClient,
	}
	basin.client = &Client{streamingClient: httpClient}

	return basin.Stream("test")
}

// spec: r1 C4
func TestCheckTailSendsStreamConfigButNotEncryptionKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *StreamConfig
		header string
	}{
		{name: "config", config: testStreamConfig(), header: testStreamConfigHeader},
		{name: "no config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
			var requests []*http.Request
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req)
				status, body := http.StatusOK, `{"tail":{"seq_num":1,"timestamp":2}}`
				if len(requests) == 1 {
					status, body = http.StatusServiceUnavailable, ""
				}
				return &http.Response{
					StatusCode: status,
					Body:       io.NopCloser(bytes.NewReader([]byte(body))),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})
			client.httpClient = &http.Client{Transport: rt}
			client.streamingClient = &http.Client{Transport: rt}
			key, err := NewEncryptionKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
			if err != nil {
				t.Fatal(err)
			}
			stream, err := client.Basin("my-basin").StreamWithOptions("s", &StreamOptions{
				EncryptionKey: &key,
				StreamConfig:  tc.config,
			})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := stream.CheckTail(context.Background()); err != nil {
				t.Fatalf("check tail: %v", err)
			}
			if len(requests) != 2 {
				t.Fatalf("got %d requests, want 2", len(requests))
			}
			for i, req := range requests {
				if got := req.Header.Get(s2StreamConfigHeader); got != tc.header {
					t.Errorf("request %d: stream config header %q, want %q", i+1, got, tc.header)
				}
				if _, present := req.Header[http.CanonicalHeaderKey(s2EncryptionKeyHeader)]; present {
					t.Errorf("request %d: sent the encryption key", i+1)
				}
			}
		})
	}
}

// spec: r1 C4
func TestEncodeStreamConfigHeaderVisibleASCII(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *StreamConfig
		want   string
	}{
		{
			name:   "empty omits unset fields",
			config: &StreamConfig{},
			want:   `{}`,
		},
		{
			name: "printable ASCII stays unescaped",
			config: &StreamConfig{
				StorageClass: new(" !#$%&'()*+,-./09:<=>?@AZ[]^_`az{|}~"),
				Timestamping: &TimestampingConfig{Mode: new(TimestampingModeClientPrefer)},
			},
			want: `{"storage_class":" !#$%&'()*+,-./09:<=>?@AZ[]^_` + "`" + `az{|}~","timestamping":{"mode":"client-prefer"}}`,
		},
		{
			name: "BMP non-ASCII escapes as uXXXX",
			config: &StreamConfig{
				StorageClass: new("café 日本語"),
				Timestamping: &TimestampingConfig{Mode: new(TimestampingMode("m\u0080\u009f\u2028\u2029"))},
			},
			want: `{"storage_class":"caf\u00e9 \u65e5\u672c\u8a9e","timestamping":{"mode":"m\u0080\u009f\u2028\u2029"}}`,
		},
		{
			name: "astral characters use UTF-16 surrogate pairs",
			config: &StreamConfig{
				StorageClass: new("🚀𐐷\U00010000\U0010FFFF"),
				Timestamping: &TimestampingConfig{Mode: new(TimestampingMode("mode-𝄞"))},
			},
			want: `{"storage_class":"\ud83d\ude80\ud801\udc37\ud800\udc00\udbff\udfff","timestamping":{"mode":"mode-\ud834\udd1e"}}`,
		},
		{
			name: "control characters and DEL are escaped",
			config: &StreamConfig{
				StorageClass: new("a\x00\x07\b\t\n\x0c\r\x1f\x7fb"),
			},
			want: `{"storage_class":"a\u0000\u0007\b\t\n\f\r\u001f\u007fb"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := encodeStreamConfigHeader(tc.config)
			if err != nil {
				t.Fatalf("encodeStreamConfigHeader: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for i := range len(got) {
				if got[i] < 0x20 || got[i] > 0x7e {
					t.Fatalf("byte %d (0x%02x) in %q is outside visible ASCII 0x20-0x7E", i, got[i], got)
				}
			}
			var decoded StreamConfig
			if err := json.Unmarshal([]byte(got), &decoded); err != nil {
				t.Fatalf("unmarshal %q: %v", got, err)
			}
			if !reflect.DeepEqual(&decoded, tc.config) {
				t.Fatalf("round-trip mismatch: got %+v, want %+v", &decoded, tc.config)
			}
		})
	}
}
