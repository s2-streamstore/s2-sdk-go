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

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// spec: r1 C2, C4
func TestStreamWithOptionsRejectsInvalidOptions(t *testing.T) {
	basin := newTestClient(t, &ClientOptions{Endpoints: testEndpoints}).Basin("my-basin")
	for _, tc := range []struct {
		name   string
		stream StreamName
		opts   *StreamOptions
	}{
		{"empty name", "", nil},
		{`name ".."`, "..", nil},
		{"zero encryption key", "s", &StreamOptions{EncryptionKey: &EncryptionKey{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := basin.StreamWithOptions(tc.stream, tc.opts)
			var validation *ValidationError
			if !errors.As(err, &validation) || stream != nil {
				t.Fatalf("got stream=%v err=%v, want a ValidationError", stream, err)
			}
		})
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
	noDelay := new(time.Duration(0))
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		RetryConfig: &RetryConfig{MaxAttempts: new(3), MinBaseDelay: noDelay, MaxBaseDelay: noDelay},
	})
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}
	basin := client.Basin("my-basin")
	derived, err := basin.StreamWithOptions("s", &StreamOptions{RetryConfig: &RetryConfig{MaxAttempts: new(1)}})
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

// spec: r1 C2, C4, C10, C13, F2
func TestStreamDerivedHandles(t *testing.T) {
	type capturedHeaders struct {
		config        string
		configPresent bool
		key           string
		keyPresent    bool
	}

	readBatchBytes, err := proto.Marshal(&pb.ReadBatch{
		Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	readFrame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}})
	ackBytes := oneRecordAckBody(t)
	ackFrame := internalframing.CreateFrame(ackBytes, false, internalframing.CompressionNone)

	var (
		mu       sync.Mutex
		captured []capturedHeaders
		wg       sync.WaitGroup
	)
	okResp := func(req *http.Request, body io.ReadCloser) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}
	}
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		const s2sContentType = "s2s/proto"
		_, configPresent := req.Header[http.CanonicalHeaderKey(s2StreamConfigHeader)]
		_, keyPresent := req.Header[http.CanonicalHeaderKey(s2EncryptionKeyHeader)]
		mu.Lock()
		captured = append(captured, capturedHeaders{
			config:        req.Header.Get(s2StreamConfigHeader),
			configPresent: configPresent,
			key:           req.Header.Get(s2EncryptionKeyHeader),
			keyPresent:    keyPresent,
		})
		mu.Unlock()

		isSession := req.Header.Get("Content-Type") == s2sContentType
		switch {
		case strings.HasSuffix(req.URL.Path, "/records/tail"):
			return okResp(req, io.NopCloser(strings.NewReader(`{"tail":{"seq_num":1,"timestamp":2}}`))), nil
		case req.Method == http.MethodPost && isSession:
			respPR, respPW := io.Pipe()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer respPW.Close()
				defer req.Body.Close()
				if _, err := internalframing.NewFrameReader(req.Body).ReadFrame(); err != nil {
					return
				}
				_, _ = respPW.Write(ackFrame)
				<-req.Context().Done()
			}()
			return okResp(req, respPR), nil
		case req.Method == http.MethodPost:
			return okResp(req, io.NopCloser(bytes.NewReader(ackBytes))), nil
		case isSession:
			return okResp(req, io.NopCloser(bytes.NewReader(readFrame))), nil
		default:
			return okResp(req, io.NopCloser(bytes.NewReader(readBatchBytes))), nil
		}
	})

	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		RetryConfig: &RetryConfig{MaxAttempts: new(1)},
	})
	defer client.Close()
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}

	keyA, err := NewEncryptionKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := NewEncryptionKey("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		t.Fatal(err)
	}
	keyBHeader := keyB.headerValue()

	configA := &StreamConfig{
		RetentionPolicy: &RetentionPolicy{Age: new(uint64(3600))},
		StorageClass:    new("café"),
	}
	const wantConfigA = `{"retention_policy":{"age":3600},"storage_class":"caf\u00e9"}`

	configB := &StreamConfig{
		StorageClass: new("🚀"),
		Timestamping: &TimestampingConfig{Mode: new(TimestampingMode("client-prefer\x7f"))},
	}
	const wantConfigB = `{"storage_class":"\ud83d\ude80","timestamping":{"mode":"client-prefer\u007f"}}`

	base, err := client.Basin("my-basin").StreamWithOptions("s", &StreamOptions{
		EncryptionKey: &keyA,
		StreamConfig:  configA,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := base.WithStreamConfig(&StreamConfig{RetentionPolicy: &RetentionPolicy{Unknown: "future"}}); !errors.As(err, new(*ValidationError)) || got != nil {
		t.Fatalf("WithStreamConfig(invalid): got stream=%v err=%v, want ValidationError", got, err)
	}
	if got, err := base.WithEncryptionKey(&EncryptionKey{}); !errors.As(err, new(*ValidationError)) || got != nil {
		t.Fatalf("WithEncryptionKey(zero): got stream=%v err=%v, want ValidationError", got, err)
	}

	withConfigB, err := base.WithStreamConfig(configB)
	if err != nil {
		t.Fatal(err)
	}
	*configB.StorageClass = "mutated"
	*configB.Timestamping.Mode = TimestampingModeArrival
	*configB = StreamConfig{}

	clearedConfig, err := withConfigB.WithStreamConfig(nil)
	if err != nil {
		t.Fatal(err)
	}

	withKeyB, err := base.WithEncryptionKey(&keyB)
	if err != nil {
		t.Fatal(err)
	}
	keyB = EncryptionKey{}

	clearedKey, err := withKeyB.WithEncryptionKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer func() {
		cancel()
		wg.Wait()
	}()

	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	readOne := &ReadOptions{Count: new(uint64(1))}
	ops := []struct {
		name        string
		isCheckTail bool
		run         func(*StreamClient) error
	}{
		{"CheckTail", true, func(s *StreamClient) error { _, err := s.CheckTail(ctx); return err }},
		{"Append", false, func(s *StreamClient) error { _, err := s.Append(ctx, input); return err }},
		{"Read", false, func(s *StreamClient) error { _, err := s.Read(ctx, readOne); return err }},
		{"AppendSession", false, func(s *StreamClient) error {
			sess, err := s.AppendSession(ctx, nil)
			if err != nil {
				return err
			}
			defer sess.Close()
			ticket, err := sess.Submit(ctx, input)
			if err != nil {
				return err
			}
			if _, err := ticket.Ack(ctx); err != nil {
				return err
			}
			return sess.Close()
		}},
		{"ReadSession", false, func(s *StreamClient) error {
			sess, err := s.ReadSession(ctx, readOne)
			if err != nil {
				return err
			}
			defer sess.Close()
			if !sess.Next() {
				if err := sess.Err(); err != nil {
					return err
				}
				return errors.New("expected record")
			}
			return sess.Close()
		}},
		{"ReadBatchSession", false, func(s *StreamClient) error {
			sess, err := s.ReadBatchSession(ctx, readOne)
			if err != nil {
				return err
			}
			defer sess.Close()
			if !sess.Next() {
				if err := sess.Err(); err != nil {
					return err
				}
				return errors.New("expected batch")
			}
			return sess.Close()
		}},
		{"Producer", false, func(s *StreamClient) error {
			prod, err := s.Producer(ctx, &ProducerOptions{Linger: new(time.Millisecond)})
			if err != nil {
				return err
			}
			defer prod.Close()
			ticket, err := prod.Submit(ctx, AppendRecord{Body: []byte("x")})
			if err != nil {
				return err
			}
			if _, err := ticket.Ack(ctx); err != nil {
				return err
			}
			return prod.Close()
		}},
	}

	for _, h := range []struct {
		name       string
		stream     *StreamClient
		wantConfig string
		wantKey    string
	}{
		{"base unchanged", base, wantConfigA, keyA.headerValue()},
		{"WithStreamConfig", withConfigB, wantConfigB, keyA.headerValue()},
		{"WithStreamConfig(nil)", clearedConfig, "", keyA.headerValue()},
		{"WithEncryptionKey", withKeyB, wantConfigA, keyBHeader},
		{"WithEncryptionKey(nil)", clearedKey, wantConfigA, ""},
	} {
		t.Run(h.name, func(t *testing.T) {
			for _, op := range ops {
				t.Run(op.name, func(t *testing.T) {
					t.Cleanup(wg.Wait)
					mu.Lock()
					captured = captured[:0]
					mu.Unlock()

					if err := op.run(h.stream); err != nil {
						t.Fatalf("%s: %v", op.name, err)
					}
					wg.Wait()

					mu.Lock()
					got := append([]capturedHeaders(nil), captured...)
					mu.Unlock()

					wantKey := h.wantKey
					if op.isCheckTail {
						wantKey = ""
					}
					want := capturedHeaders{
						config:        h.wantConfig,
						configPresent: h.wantConfig != "",
						key:           wantKey,
						keyPresent:    wantKey != "",
					}
					if len(got) != 1 || got[0] != want {
						t.Fatalf("got %+v, want [%+v]", got, want)
					}
				})
			}
		})
	}
}
