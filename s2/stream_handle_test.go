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

// spec: r1 C2, C4, C13, F2
func TestStreamDerivedHandlesValidation(t *testing.T) {
	var attempts atomic.Int32
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts.Add(1)
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
	})
	noDelay := new(time.Duration(0))
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		RetryConfig: &RetryConfig{MaxAttempts: new(3), MinBaseDelay: noDelay, MaxBaseDelay: noDelay},
	})
	defer client.Close()
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}

	base, err := client.Basin("my-basin").StreamWithOptions("s", &StreamOptions{
		RetryConfig: &RetryConfig{MaxAttempts: new(1)},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		config *StreamConfig
	}{
		{"unknown retention policy", &StreamConfig{RetentionPolicy: &RetentionPolicy{Unknown: "some-future-kind"}}},
		{"empty retention policy", &StreamConfig{RetentionPolicy: &RetentionPolicy{}}},
		{"both retention kinds", &StreamConfig{RetentionPolicy: &RetentionPolicy{Age: new(uint64(60)), Infinite: &InfiniteRetention{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			derived, err := base.WithStreamConfig(tc.config)
			var validation *ValidationError
			if !errors.As(err, &validation) || derived != nil {
				t.Fatalf("WithStreamConfig: got stream=%v err=%v, want a ValidationError", derived, err)
			}
		})
	}

	derived, err := base.WithEncryptionKey(&EncryptionKey{})
	var validation *ValidationError
	if !errors.As(err, &validation) || derived != nil {
		t.Fatalf("WithEncryptionKey(zero): got stream=%v err=%v, want a ValidationError", derived, err)
	}

	withCfg, err := base.WithStreamConfig(&StreamConfig{StorageClass: new("express")})
	if err != nil {
		t.Fatalf("WithStreamConfig(valid): %v", err)
	}
	key, err := NewEncryptionKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	withKey, err := base.WithEncryptionKey(&key)
	if err != nil {
		t.Fatalf("WithEncryptionKey(valid): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name   string
		stream *StreamClient
	}{
		{"WithStreamConfig", withCfg},
		{"WithEncryptionKey", withKey},
	} {
		attempts.Store(0)
		_, _ = tc.stream.CheckTail(ctx)
		if got := attempts.Load(); got != 1 {
			t.Fatalf("%s lost RetryConfig: got %d attempts, want 1", tc.name, got)
		}
	}
}

// spec: r1 C4, C10, C13
func TestStreamDerivedHandlesHeadersAcrossOperations(t *testing.T) {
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
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"tail":{"seq_num":1,"timestamp":2}}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		case req.Method == http.MethodPost && isSession:
			respPR, respPW := io.Pipe()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer respPW.Close()
				defer req.Body.Close()
				fr := internalframing.NewFrameReader(req.Body)
				if _, err := fr.ReadFrame(); err != nil {
					return
				}
				_, _ = respPW.Write(ackFrame)
				<-req.Context().Done()
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       respPR,
				Header:     make(http.Header),
				Request:    req,
			}, nil
		case req.Method == http.MethodPost:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(ackBytes)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		case isSession:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(readFrame)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(readBatchBytes)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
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

	withConfigB, err := base.WithStreamConfig(configB)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating configB after deriving must not affect withConfigB (spec C10).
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
	// Mutating keyB after deriving must not affect withKeyB (spec C10).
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
	ops := []struct {
		name        string
		isCheckTail bool
		run         func(*testing.T, *StreamClient)
	}{
		{
			name:        "CheckTail",
			isCheckTail: true,
			run: func(t *testing.T, s *StreamClient) {
				if _, err := s.CheckTail(ctx); err != nil {
					t.Fatalf("CheckTail: %v", err)
				}
			},
		},
		{
			name: "Append",
			run: func(t *testing.T, s *StreamClient) {
				if _, err := s.Append(ctx, input); err != nil {
					t.Fatalf("Append: %v", err)
				}
			},
		},
		{
			name: "Read",
			run: func(t *testing.T, s *StreamClient) {
				if _, err := s.Read(ctx, &ReadOptions{Count: new(uint64(1))}); err != nil {
					t.Fatalf("Read: %v", err)
				}
			},
		},
		{
			name: "AppendSession",
			run: func(t *testing.T, s *StreamClient) {
				session, err := s.AppendSession(ctx, nil)
				if err != nil {
					t.Fatalf("AppendSession: %v", err)
				}
				defer session.Close()
				ticket, err := session.Submit(ctx, input)
				if err != nil {
					t.Fatalf("AppendSession.Submit: %v", err)
				}
				if _, err := ticket.Ack(ctx); err != nil {
					t.Fatalf("AppendSession.Ack: %v", err)
				}
				if err := session.Close(); err != nil {
					t.Fatalf("AppendSession.Close: %v", err)
				}
			},
		},
		{
			name: "ReadSession",
			run: func(t *testing.T, s *StreamClient) {
				session, err := s.ReadSession(ctx, &ReadOptions{Count: new(uint64(1))})
				if err != nil {
					t.Fatalf("ReadSession: %v", err)
				}
				defer session.Close()
				if !session.Next() {
					t.Fatalf("ReadSession.Next: expected record, err=%v", session.Err())
				}
				if err := session.Close(); err != nil {
					t.Fatalf("ReadSession.Close: %v", err)
				}
			},
		},
		{
			name: "ReadBatchSession",
			run: func(t *testing.T, s *StreamClient) {
				session, err := s.ReadBatchSession(ctx, &ReadOptions{Count: new(uint64(1))})
				if err != nil {
					t.Fatalf("ReadBatchSession: %v", err)
				}
				defer session.Close()
				if !session.Next() {
					t.Fatalf("ReadBatchSession.Next: expected batch, err=%v", session.Err())
				}
				if err := session.Close(); err != nil {
					t.Fatalf("ReadBatchSession.Close: %v", err)
				}
			},
		},
		{
			name: "Producer",
			run: func(t *testing.T, s *StreamClient) {
				producer, err := s.Producer(ctx, &ProducerOptions{Linger: new(time.Millisecond)})
				if err != nil {
					t.Fatalf("Producer: %v", err)
				}
				defer producer.Close()
				ticket, err := producer.Submit(ctx, AppendRecord{Body: []byte("x")})
				if err != nil {
					t.Fatalf("Producer.Submit: %v", err)
				}
				if _, err := ticket.Ack(ctx); err != nil {
					t.Fatalf("Producer.Ack: %v", err)
				}
				if err := producer.Close(); err != nil {
					t.Fatalf("Producer.Close: %v", err)
				}
			},
		},
	}

	handles := []struct {
		name       string
		stream     *StreamClient
		wantConfig string
		wantKey    string
	}{
		{name: "base unchanged", stream: base, wantConfig: wantConfigA, wantKey: keyA.headerValue()},
		{name: "WithStreamConfig replaces config and keeps key", stream: withConfigB, wantConfig: wantConfigB, wantKey: keyA.headerValue()},
		{name: "WithStreamConfig(nil) clears config and keeps key", stream: clearedConfig, wantConfig: "", wantKey: keyA.headerValue()},
		{name: "WithEncryptionKey replaces key and keeps config", stream: withKeyB, wantConfig: wantConfigA, wantKey: keyBHeader},
		{name: "WithEncryptionKey(nil) clears key and keeps config", stream: clearedKey, wantConfig: wantConfigA, wantKey: ""},
	}

	for _, h := range handles {
		t.Run(h.name, func(t *testing.T) {
			for _, op := range ops {
				t.Run(op.name, func(t *testing.T) {
					t.Cleanup(wg.Wait)
					mu.Lock()
					captured = captured[:0]
					mu.Unlock()

					op.run(t, h.stream)
					wg.Wait()

					mu.Lock()
					got := append([]capturedHeaders(nil), captured...)
					mu.Unlock()

					if len(got) != 1 {
						t.Fatalf("got %d requests, want 1", len(got))
					}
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
					if got[0] != want {
						t.Fatalf("headers = %+v, want %+v", got[0], want)
					}
				})
			}
		})
	}
}
