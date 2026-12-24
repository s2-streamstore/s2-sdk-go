package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

type basinHeaderRoundTripper struct {
	header   string
	url      string
	requests int
}

type stubRoundTripper struct{}

func (*stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	panic("unexpected request")
}

func (r *basinHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.requests++
	r.header = req.Header.Get("s2-basin")
	r.url = req.URL.String()
	body := io.NopCloser(strings.NewReader(`{"streams":[],"has_more":false}`))
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       body,
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func TestClient_CustomHTTPClientPreserved(t *testing.T) {
	customTransport := &stubRoundTripper{}
	customClient := &http.Client{
		Transport: customTransport,
		Timeout:   23 * time.Second,
	}

	client := newTestClient(t, &ClientOptions{
		HTTPClient:        customClient,
		RequestTimeout:    new(time.Second),
		ConnectionTimeout: new(time.Second),
	})
	if client.httpClient.Timeout != 23*time.Second {
		t.Fatalf("expected caller-provided timeout to be retained, got %s", client.httpClient.Timeout)
	}

	userAgentTransport, ok := client.httpClient.Transport.(userAgentRoundTripper)
	if !ok {
		t.Fatalf("expected user-agent transport, got %T", client.httpClient.Transport)
	}
	if userAgentTransport.base != customTransport {
		t.Fatalf("expected caller-provided transport to be retained, got %T", userAgentTransport.base)
	}
}

func TestSharedBasinEndpoint_UsesBasinHeader(t *testing.T) {
	rt := &basinHeaderRoundTripper{}
	httpClient := &http.Client{Transport: rt, Timeout: 1 * time.Second}

	client := newTestClient(t, &ClientOptions{
		Endpoints:  &Endpoints{Account: "http://account.test", Basin: "http://shared.test"},
		HTTPClient: httpClient,
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := client.Basin("my-basin").Streams.List(ctx, nil)
	if err != nil {
		t.Fatalf("list streams failed: %v", err)
	}
	if rt.requests != 1 {
		t.Fatalf("expected 1 request, got %d", rt.requests)
	}
	if rt.header != "my-basin" {
		t.Fatalf("expected basin header %q, got %q", "my-basin", rt.header)
	}
	if rt.url != "http://shared.test/v1/streams" {
		t.Fatalf("expected request URL %q, got %q", "http://shared.test/v1/streams", rt.url)
	}

	client = newTestClient(t, &ClientOptions{
		Endpoints:  &Endpoints{Account: "http://account.test", Basin: "http://{basin}.basin.test:8080"},
		HTTPClient: httpClient,
	})
	if _, err := client.Basin("my-basin").Streams.List(ctx, nil); err != nil {
		t.Fatalf("list streams failed: %v", err)
	}
	if rt.header != "" || rt.url != "http://my-basin.basin.test:8080/v1/streams" {
		t.Fatalf("placeholder endpoint: expected no basin header and the basin in the host, got header %q, URL %q", rt.header, rt.url)
	}
}

// spec: r1 C2
func TestInvalidSettingsFailConstruction(t *testing.T) {
	cases := []struct {
		name string
		opts ClientOptions
	}{
		{"zero request timeout", ClientOptions{RequestTimeout: new(time.Duration(0))}},
		{"negative connection timeout", ClientOptions{ConnectionTimeout: new(-time.Second)}},
		{"unknown compression", ClientOptions{Compression: CompressionType(9)}},
		{"zero max attempts", ClientOptions{RetryConfig: &RetryConfig{MaxAttempts: new(0)}}},
		{"min delay above the default max", ClientOptions{RetryConfig: &RetryConfig{MinBaseDelay: new(2 * time.Second)}}},
		{"unknown append retry policy", ClientOptions{RetryConfig: &RetryConfig{AppendRetryPolicy: "sometimes"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("token", &tc.opts)
			var validationErr *ValidationError
			if client != nil || !errors.As(err, &validationErr) {
				t.Fatalf("expected ValidationError, got %v, %v", client, err)
			}
		})
	}

	t.Setenv(envAccessToken, "token")
	t.Setenv(envAccountEndpoint, "http://localhost:8080")
	t.Setenv(envBasinEndpoint, "http://localhost:8080")
	if client, err := FromEnv(&ClientOptions{Endpoints: testEndpoints}); client != nil || !errors.As(err, new(*ValidationError)) {
		t.Fatalf("FromEnv with endpoints in both places: expected ValidationError, got %v, %v", client, err)
	}

	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	stream, err := client.Basin("my-basin").StreamWithOptions("s", &StreamOptions{
		RetryConfig: &RetryConfig{MinBaseDelay: new(2 * time.Second)},
	})
	var validationErr *ValidationError
	if stream != nil || !errors.As(err, &validationErr) {
		t.Fatalf("stream with min delay above the client's max: expected ValidationError, got %v, %v", stream, err)
	}

	// An explicit 0 is out of range, not a request for the default.
	ctx := context.Background()
	stream = client.Basin("my-basin").Stream("s")
	for name, open := range map[string]func() error{
		"session MaxUnackedBytes": func() error {
			session, err := stream.AppendSession(ctx, &AppendSessionOptions{MaxUnackedBytes: new(uint64(0))})
			if err == nil {
				_ = session.Close()
			}
			return err
		},
		"Producer MaxUnackedBytes": func() error {
			producer, err := stream.Producer(ctx, &ProducerOptions{MaxUnackedBytes: new(uint64(0))})
			if err == nil {
				_ = producer.Close()
			}
			return err
		},
		"BatchAccumulator MaxBatchBytes": func() error {
			_, err := NewBatchAccumulator(&BatchingOptions{MaxBatchBytes: new(uint64(0))})
			return err
		},
	} {
		if err := open(); !errors.As(err, &validationErr) {
			t.Fatalf("zero %s: expected ValidationError, got %v", name, err)
		}
	}
}

func TestZeroBaseDelayRetriesWithoutWaiting(t *testing.T) {
	attempts := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: new(5), MinBaseDelay: new(time.Duration(0)), MaxBaseDelay: new(time.Duration(0))},
	})
	start := time.Now()
	_, _ = client.Basins.List(context.Background(), nil)
	if attempts != 5 {
		t.Fatalf("expected 5 attempts, got %d", attempts)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("expected no backoff, took %v", elapsed)
	}
}

// spec: r1 C6
func TestClientAdvertisesOnlyItsCompressionOnCallsWithoutAResponseBody(t *testing.T) {
	var gotAcceptEncoding string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotAcceptEncoding = req.Header.Get("Accept-Encoding")
		body, err := internalframing.Compress([]byte(`{"code":"permission_denied","message":"no"}`), internalframing.CompressionZstd)
		if err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("Content-Encoding", CompressionZstd.ContentEncoding())
		return &http.Response{StatusCode: http.StatusForbidden, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	})
	client := newTestClient(t, &ClientOptions{
		HTTPClient:  &http.Client{Transport: rt},
		Compression: CompressionZstd,
	})
	err := client.Basin("my-basin").Streams.Delete(context.Background(), "s")
	if want := CompressionZstd.AcceptEncoding(); gotAcceptEncoding != want {
		t.Errorf("got Accept-Encoding %q, want %q", gotAcceptEncoding, want)
	}
	var serverErr *ServerError
	if !errors.As(err, &serverErr) || serverErr.Code != "permission_denied" {
		t.Fatalf("got %v, want a ServerError with code permission_denied", err)
	}
}

// spec: r1 C6
func TestClient_UnaryRequestCompression(t *testing.T) {
	var gotContentEncoding, gotAcceptEncoding string
	var gotBody []byte
	var respStatus int
	var respBody []byte
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotContentEncoding = req.Header.Get("Content-Encoding")
		gotAcceptEncoding = req.Header.Get("Accept-Encoding")
		var err error
		gotBody, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: respStatus,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(respBody)),
			Request:    req,
		}, nil
	})
	client := newTestClient(t, &ClientOptions{
		HTTPClient:  &http.Client{Transport: rt},
		Compression: CompressionZstd,
	})
	wantEncoding := CompressionZstd.ContentEncoding()

	// JSON body smaller than 1 KiB stays uncompressed.
	respStatus = http.StatusCreated
	respBody = []byte(`{"name":"my-basin","scope":"aws:us-east-1","state":"active"}`)
	if _, err := client.Basins.Create(context.Background(), CreateBasinArgs{Basin: "my-basin"}); err != nil {
		t.Fatalf("create basin: %v", err)
	}
	if gotContentEncoding != "" || gotAcceptEncoding != wantEncoding {
		t.Fatalf("small JSON: got Content-Encoding=%q Accept-Encoding=%q, want \"\" / %q", gotContentEncoding, gotAcceptEncoding, wantEncoding)
	}
	if !bytes.Contains(gotBody, []byte(`"my-basin"`)) {
		t.Fatalf("small JSON: expected uncompressed body containing basin name, got %q", gotBody)
	}

	// JSON body of at least 1 KiB is compressed.
	cidrs := make([]string, 32)
	for i := range cidrs {
		cidrs[i] = fmt.Sprintf("2001:0db8:0000:0000:0000:0000:0000:%04x/128", i)
	}
	respStatus = http.StatusCreated
	respBody = []byte(`{"slug":"large-policy","nonce":"n1","created_at":"2026-01-01T00:00:00Z","policy":{"public_net":{"cidrs":["2001:db8::/32"]}}}`)
	if _, err := client.NetworkPolicies.Create(context.Background(), CreateNetworkPolicyArgs{
		Slug:   "large-policy",
		Policy: NetworkPolicy{PublicNet: &PublicNetPolicy{Cidrs: cidrs}},
	}); err != nil {
		t.Fatalf("create network policy: %v", err)
	}
	if gotContentEncoding != wantEncoding || gotAcceptEncoding != wantEncoding {
		t.Fatalf("large JSON: got Content-Encoding=%q Accept-Encoding=%q, want %q / %q", gotContentEncoding, gotAcceptEncoding, wantEncoding, wantEncoding)
	}
	decompressed, err := internalframing.Decompress(gotBody, internalframing.CompressionZstd)
	if err != nil || !bytes.Contains(decompressed, []byte(`"large-policy"`)) {
		t.Fatalf("large JSON: expected valid zstd body, err=%v body=%q", err, decompressed)
	}

	ackBytes, err := proto.Marshal(&pb.AppendAck{
		Start: &pb.StreamPosition{SeqNum: 0, Timestamp: 1},
		End:   &pb.StreamPosition{SeqNum: 1, Timestamp: 1},
		Tail:  &pb.StreamPosition{SeqNum: 1, Timestamp: 1},
	})
	if err != nil {
		t.Fatalf("marshal ack: %v", err)
	}
	stream := client.Basin("my-basin").Stream("s")

	// Protobuf body smaller than 1 KiB stays uncompressed.
	respStatus = http.StatusOK
	respBody = ackBytes
	if _, err := stream.Append(context.Background(), &AppendInput{
		Records: []AppendRecord{{Body: []byte("small")}},
	}); err != nil {
		t.Fatalf("small append: %v", err)
	}
	if gotContentEncoding != "" || gotAcceptEncoding != wantEncoding {
		t.Fatalf("small proto: got Content-Encoding=%q Accept-Encoding=%q, want \"\" / %q", gotContentEncoding, gotAcceptEncoding, wantEncoding)
	}
	var smallProto pb.AppendInput
	if err := proto.Unmarshal(gotBody, &smallProto); err != nil || len(smallProto.Records) != 1 || string(smallProto.Records[0].Body) != "small" {
		t.Fatalf("small proto: expected uncompressed protobuf body, err=%v records=%v", err, smallProto.Records)
	}

	// Protobuf body of at least 1 KiB is compressed.
	largePayload := bytes.Repeat([]byte("b"), 2*internalframing.CompressionThreshold)
	respStatus = http.StatusOK
	respBody = ackBytes
	if _, err := stream.Append(context.Background(), &AppendInput{
		Records: []AppendRecord{{Body: largePayload}},
	}); err != nil {
		t.Fatalf("large append: %v", err)
	}
	if gotContentEncoding != wantEncoding || gotAcceptEncoding != wantEncoding {
		t.Fatalf("large proto: got Content-Encoding=%q Accept-Encoding=%q, want %q / %q", gotContentEncoding, gotAcceptEncoding, wantEncoding, wantEncoding)
	}
	decompressed, err = internalframing.Decompress(gotBody, internalframing.CompressionZstd)
	if err != nil {
		t.Fatalf("large proto: decompress: %v", err)
	}
	var largeProto pb.AppendInput
	if err := proto.Unmarshal(decompressed, &largeProto); err != nil || len(largeProto.Records) != 1 || !bytes.Equal(largeProto.Records[0].Body, largePayload) {
		t.Fatalf("large proto: expected valid zstd protobuf body, err=%v", err)
	}

	// Incompressible protobuf body of at least 1 KiB falls back to uncompressed.
	incompressible := make([]byte, 2*internalframing.CompressionThreshold)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range incompressible {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		incompressible[i] = byte(x)
	}
	respStatus = http.StatusOK
	respBody = ackBytes
	if _, err := stream.Append(context.Background(), &AppendInput{
		Records: []AppendRecord{{Body: incompressible}},
	}); err != nil {
		t.Fatalf("incompressible append: %v", err)
	}
	if gotContentEncoding != "" || gotAcceptEncoding != wantEncoding {
		t.Fatalf("incompressible proto: got Content-Encoding=%q Accept-Encoding=%q, want \"\" / %q", gotContentEncoding, gotAcceptEncoding, wantEncoding)
	}
	var rawProto pb.AppendInput
	if err := proto.Unmarshal(gotBody, &rawProto); err != nil || len(rawProto.Records) != 1 || !bytes.Equal(rawProto.Records[0].Body, incompressible) {
		t.Fatalf("incompressible proto: expected uncompressed fallback body, err=%v", err)
	}
}

func TestClient_InvalidBasinNameSendsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var sent atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sent.Add(1)
		return nil, errors.New("request sent to " + req.URL.Host)
	})
	t.Setenv(envAccessToken, "token")
	t.Setenv(envAccountEndpoint, "https://a.example.com")
	t.Setenv(envBasinEndpoint, "https://{basin}.b.example.com")
	client, err := FromEnv(&ClientOptions{
		HTTPClient:  &http.Client{Transport: transport},
		RetryConfig: &RetryConfig{MaxAttempts: new(3), MinBaseDelay: new(time.Millisecond), MaxBaseDelay: new(time.Millisecond)},
	})
	if err != nil {
		t.Fatalf("from env: %v", err)
	}
	client.streamingClient = &http.Client{Transport: transport}

	expectValidation := func(name string, err error) {
		t.Helper()
		var validationErr *ValidationError
		if !errors.As(err, &validationErr) {
			t.Errorf("%s: expected ValidationError, got %v", name, err)
		}
	}

	for _, name := range []string{"evil.com#", "a b", ""} {
		t.Run(name, func(t *testing.T) {
			basin := client.Basin(name)
			stream := basin.Stream("s")

			_, err := basin.Streams.List(ctx, nil)
			expectValidation("list streams", err)
			_, err = stream.CheckTail(ctx)
			expectValidation("check tail", err)
			_, err = stream.Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			expectValidation("append", err)
			_, err = stream.AppendSession(ctx, nil)
			expectValidation("append session", err)
			_, err = stream.ReadSession(ctx, nil)
			expectValidation("read session", err)
		})
	}

	if n := sent.Load(); n != 0 {
		t.Fatalf("expected no requests, got %d", n)
	}
}

// spec: r1 L3
func TestClientFormattingRedactsAccessToken(t *testing.T) {
	client, err := New("secret-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	basin := client.Basin("my-basin")
	stream, err := basin.Stream("my-stream").WithAccessToken("derived-stream-secret")
	if err != nil {
		t.Fatal(err)
	}
	// fmt skips Format methods on a caller's unexported fields. When a verb
	// such as %s doesn't fit a pointer field, fmt prints the Client or
	// StreamClient it points to by reflection.
	type holder struct {
		client      *Client
		stream      *StreamClient
		clientValue Client
		basinValue  BasinClient
	}
	values := map[string]any{
		"client": client, "*client": *client, "basin": basin, "*basin": *basin,
		"stream": stream, "*stream": *stream,
		"Basins": client.Basins, "AccessTokens": client.AccessTokens, "Metrics": client.Metrics,
		"Locations": client.Locations, "NetworkPolicies": client.NetworkPolicies, "Streams": basin.Streams,
		"holder": holder{client: client, stream: stream, clientValue: *client, basinValue: *basin},
	}
	secrets := []string{"secret-token", "derived-stream-secret"}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%t", "%c", "%U", "%e", "%p"} {
		for name, value := range values {
			out := fmt.Sprintf(verb, value)
			lower := strings.ToLower(out)
			for _, tok := range secrets {
				if strings.Contains(out, tok) || strings.Contains(lower, fmt.Sprintf("%x", tok)) {
					t.Errorf("%s with %s leaks the token %q: %s", name, verb, tok, out)
				}
			}
		}
	}
}

func TestCallerInputsAreReadOnce(t *testing.T) {
	age := uint64(100)
	cfg := &StreamConfig{RetentionPolicy: &RetentionPolicy{Age: &age}}
	var bodies []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			age = 999 // the caller changes its config while the call is retrying
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
		}
		return jsonResponse(http.StatusCreated, "", `{"name":"s","created_at":"2026-01-01T00:00:00Z"}`), nil
	})
	hc := &http.Client{Transport: rt, Timeout: time.Second}
	delay, attempts := time.Millisecond, 2
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  hc,
		RetryConfig: &RetryConfig{MaxAttempts: &attempts, MinBaseDelay: &delay, MaxBaseDelay: &delay},
	})
	delay, attempts = time.Hour, 1
	if minDelay, maxDelay := client.retryConfig.delays(); minDelay != time.Millisecond || maxDelay != time.Millisecond {
		t.Fatalf("changing the caller's delay after New changed the client's to %v, %v", minDelay, maxDelay)
	}
	if _, wrapped := hc.Transport.(userAgentRoundTripper); wrapped {
		t.Fatal("New modified the caller's http.Client")
	}

	if _, err := client.Basin("my-basin").Streams.Create(context.Background(), CreateStreamArgs{Stream: "s", Config: cfg}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("expected the retry to resend the original body, got %q", bodies)
	}
}

// spec: r1 C7
func TestRequestsSendSDKUserAgent(t *testing.T) {
	var got string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		got = req.Header.Get("User-Agent")
		return jsonResponse(http.StatusOK, "", `[]`), nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, HTTPClient: &http.Client{Transport: rt}})
	if _, err := client.Locations.List(context.Background()); err != nil {
		t.Fatalf("list locations: %v", err)
	}
	if want := "s2-sdk-go/dev (" + runtime.Version() + ")"; got != want {
		t.Fatalf("User-Agent %q, want %q", got, want)
	}
	for version, want := range map[string]string{
		"v0.29.0":                            "s2-sdk-go/0.29.0",
		"v0.0.0-20261207120000-abcdef123456": "s2-sdk-go/0.0.0-20261207120000-abcdef123456",
		"":                                   "s2-sdk-go/dev",
		"(devel)":                            "s2-sdk-go/dev",
	} {
		if got := userAgent(version); got != want+" ("+runtime.Version()+")" {
			t.Errorf("version %q: User-Agent %q, want %q", version, got, want)
		}
	}
}

// spec: r1 T7b
func TestRequestTimeoutAppliesToUnaryCalls(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	for name, httpClient := range map[string]*http.Client{"SDK pool": nil, "caller HTTPClient": {}} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, &ClientOptions{
				Endpoints:      &Endpoints{Account: srv.URL, Basin: srv.URL},
				HTTPClient:     httpClient,
				RequestTimeout: new(100 * time.Millisecond),
				RetryConfig:    &RetryConfig{MaxAttempts: new(1)},
			})
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := client.Locations.List(ctx)
			var timeoutErr *TimeoutError
			if !errors.As(err, &timeoutErr) {
				t.Fatalf("expected TimeoutError, got %T: %v", err, err)
			}
		})
	}
}

// spec: r1 C13
func TestRetryOverridesKeepUnsetSettingsFromTheParentHandle(t *testing.T) {
	var attempts int
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
	})
	zero := new(time.Duration(0))
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt},
		RetryConfig: &RetryConfig{MaxAttempts: new(4), MinBaseDelay: zero, MaxBaseDelay: zero},
	})
	derived, err := client.WithRetryConfig(&RetryConfig{MaxAttempts: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	basin, err := derived.Basin("my-basin").WithRetryConfig(&RetryConfig{MaxAttempts: new(3)})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := basin.Stream("s").WithRetryConfig(&RetryConfig{MaxAttempts: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	delaysOnly, err := stream.WithRetryConfig(&RetryConfig{MinBaseDelay: zero})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := time.Now()
	for _, tc := range []struct {
		name string
		call func()
		want int
	}{
		{"client", func() { _, _ = client.Basins.List(ctx, nil) }, 4},
		{"derived client", func() { _, _ = derived.Basins.List(ctx, nil) }, 2},
		{"derived basin", func() { _, _ = basin.Streams.List(ctx, nil) }, 3},
		{"stream from derived basin", func() { _, _ = basin.Stream("s").CheckTail(ctx) }, 3},
		{"derived stream", func() { _, _ = stream.CheckTail(ctx) }, 1},
		{"stream overriding only a delay", func() { _, _ = delaysOnly.CheckTail(ctx) }, 1},
		{"sibling basin", func() { _, _ = derived.Basin("my-basin").Streams.List(ctx, nil) }, 2},
	} {
		attempts = 0
		tc.call()
		if attempts != tc.want {
			t.Fatalf("%s: got %d attempts, want %d", tc.name, attempts, tc.want)
		}
	}
	// The zero delays are inherited, not reset to the 100ms-1s defaults.
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expected no backoff, took %v", elapsed)
	}
	if _, err := derived.WithRetryConfig(&RetryConfig{MinBaseDelay: new(time.Second)}); !errors.As(err, new(*ValidationError)) {
		t.Fatalf("min delay above the inherited max: expected ValidationError, got %v", err)
	}
}

// spec: r1 C13
func TestDerivedClientSharesClose(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	derived, err := client.WithRetryConfig(&RetryConfig{MaxAttempts: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Basins.List(context.Background(), nil); !errors.As(err, new(*ClientClosedError)) {
		t.Fatalf("parent after closing the derived client: expected ClientClosedError, got %v", err)
	}
}

func assertInvalidAccessToken[T any](t *testing.T, name, bad string, got *T, err error) {
	t.Helper()
	if got != nil || !errors.As(err, new(*ValidationError)) {
		t.Fatalf("%s(%q): got (%v, %v), want (nil, *ValidationError)", name, bad, got, err)
	}
	if bad != "" && strings.Contains(err.Error(), "secret") {
		t.Fatalf("%s(%q): error leaked secret: %v", name, bad, err)
	}
}

// spec: r1 C1, C2, C12, C13, C14, L3
func TestClientWithAccessTokenSharesPoolAndIsolatesTokens(t *testing.T) {
	type seenReq struct {
		method         string
		path           string
		auth           string
		basin          string
		acceptEncoding string
		encryptionKey  string
		streamConfig   string
	}

	readBatchBytes, err := proto.Marshal(&pb.ReadBatch{
		Records: []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	readFrame := buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0, Body: []byte("ok")}})
	ackBytes := oneRecordAckBody(t)

	var (
		mu              sync.Mutex
		seen            []seenReq
		conns           atomic.Int32
		inflightCalls   atomic.Int32
		inflightStarted = make(chan struct{})
		releaseInflight = make(chan struct{})
	)

	writeJSON := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenReq{
			method:         r.Method,
			path:           r.URL.Path,
			auth:           r.Header.Get("Authorization"),
			basin:          r.Header.Get("s2-basin"),
			acceptEncoding: r.Header.Get("Accept-Encoding"),
			encryptionKey:  r.Header.Get(s2EncryptionKeyHeader),
			streamConfig:   r.Header.Get(s2StreamConfigHeader),
		})
		mu.Unlock()

		const s2sContentType = "s2s/proto"
		isSession := r.Header.Get("Content-Type") == s2sContentType
		switch {
		case r.URL.Path == "/v1/basins":
			writeJSON(w, http.StatusOK, `{"basins":[],"has_more":false}`)
		case r.URL.Path == "/v1/streams":
			writeJSON(w, http.StatusOK, `{"streams":[],"has_more":false}`)
		case r.URL.Path == "/v1/streams/inflight/records/tail":
			if inflightCalls.Add(1) == 1 {
				close(inflightStarted)
				select {
				case <-releaseInflight:
				case <-r.Context().Done():
					return
				}
				writeJSON(w, http.StatusServiceUnavailable, `{"code":"unavailable","message":"retry"}`)
				return
			}
			writeJSON(w, http.StatusOK, `{"tail":{"seq_num":1,"timestamp":1000}}`)
		case r.URL.Path == "/v1/streams/retry/records/tail":
			writeJSON(w, http.StatusServiceUnavailable, `{"code":"unavailable","message":"retry"}`)
		case strings.HasSuffix(r.URL.Path, "/records/tail"):
			writeJSON(w, http.StatusOK, `{"tail":{"seq_num":42,"timestamp":1000}}`)
		case r.Method == http.MethodPost && isSession:
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Type", s2sContentType)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			frames := internalframing.NewFrameReader(r.Body)
			for seq := uint64(0); ; seq++ {
				if _, err := frames.ReadFrame(); err != nil {
					return
				}
				ack, err := proto.Marshal(&pb.AppendAck{
					Start: &pb.StreamPosition{SeqNum: seq},
					End:   &pb.StreamPosition{SeqNum: seq + 1},
					Tail:  &pb.StreamPosition{SeqNum: seq + 1},
				})
				if err != nil {
					return
				}
				_, _ = w.Write(internalframing.CreateFrame(ack, false, internalframing.CompressionNone))
				if flusher != nil {
					flusher.Flush()
				}
			}
		case r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/protobuf")
			_, _ = w.Write(ackBytes)
		case isSession:
			w.Header().Set("Content-Type", s2sContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(readFrame)
		default:
			w.Header().Set("Content-Type", "application/protobuf")
			_, _ = w.Write(readBatchBytes)
		}
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	zero := new(time.Duration(0))
	client, err := New("parent-token", &ClientOptions{
		Endpoints:   &Endpoints{Account: srv.URL, Basin: srv.URL},
		Compression: CompressionZstd,
		RetryConfig: &RetryConfig{MaxAttempts: new(4), MinBaseDelay: zero, MaxBaseDelay: zero},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	keyA, err := NewEncryptionKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := NewEncryptionKey("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		t.Fatal(err)
	}
	configA := &StreamConfig{RetentionPolicy: &RetentionPolicy{Age: new(uint64(3600))}}
	const wantConfigA = `{"retention_policy":{"age":3600}}`
	wantEncoding := CompressionZstd.AcceptEncoding()

	baseBasin := client.Basin("my-basin")
	retryBasin, err := baseBasin.WithRetryConfig(&RetryConfig{MaxAttempts: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	baseStream, err := baseBasin.StreamWithOptions("s", &StreamOptions{
		EncryptionKey: &keyA,
		StreamConfig:  configA,
	})
	if err != nil {
		t.Fatal(err)
	}
	retryStream, err := baseBasin.StreamWithOptions("retry", &StreamOptions{
		StreamConfig: configA,
		RetryConfig:  &RetryConfig{MaxAttempts: new(2)},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", "secret\nline", "secret\rline", "secret\x00nul", "secret\x7fdel", "secret ", "secret\t"} {
		c, err := client.WithAccessToken(bad)
		assertInvalidAccessToken(t, "Client.WithAccessToken", bad, c, err)
		b, err := baseBasin.WithAccessToken(bad)
		assertInvalidAccessToken(t, "BasinClient.WithAccessToken", bad, b, err)
		s, err := baseStream.WithAccessToken(bad)
		assertInvalidAccessToken(t, "StreamClient.WithAccessToken", bad, s, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var inflightWG sync.WaitGroup
	defer inflightWG.Wait()
	defer cancel()

	readOne := &ReadOptions{Count: new(uint64(1))}
	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}

	openedRead, err := baseStream.ReadSession(ctx, readOne)
	if err != nil {
		t.Fatalf("open parent read session: %v", err)
	}
	defer openedRead.Close()

	openedAppend, err := baseStream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("open parent append session: %v", err)
	}
	defer openedAppend.Close()
	// Start the append session stream before deriving handles and leave it
	// open while derived sessions run so distinct tokens multiplex concurrently
	// on one HTTP/2 connection.
	if ticket, err := openedAppend.Submit(ctx, input); err != nil {
		t.Fatalf("already-opened append submit 1: %v", err)
	} else if _, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("already-opened append ack 1: %v", err)
	}

	inflightErrCh := make(chan error, 1)
	inflightWG.Add(1)
	go func() {
		defer inflightWG.Done()
		_, err := baseBasin.Stream("inflight").CheckTail(ctx)
		inflightErrCh <- err
	}()
	select {
	case <-inflightStarted:
	case <-ctx.Done():
		t.Fatal("in-flight request never reached server")
	}

	derivedClient, err := client.WithAccessToken("client-token")
	if err != nil {
		t.Fatal(err)
	}
	derivedBasin, err := retryBasin.WithAccessToken("basin-token")
	if err != nil {
		t.Fatal(err)
	}
	derivedStream, err := baseStream.WithAccessToken("stream-token")
	if err != nil {
		t.Fatal(err)
	}
	childStreamWithKeyB, err := derivedStream.WithEncryptionKey(&keyB)
	if err != nil {
		t.Fatal(err)
	}
	childStreamReoverridden, err := derivedStream.WithAccessToken("stream-token-2")
	if err != nil {
		t.Fatal(err)
	}
	derivedRetryStream, err := retryStream.WithAccessToken("stream-retry-token")
	if err != nil {
		t.Fatal(err)
	}

	close(releaseInflight)
	if err := <-inflightErrCh; err != nil {
		t.Fatalf("in-flight check tail: %v", err)
	}
	if !openedRead.Next() {
		t.Fatalf("already-opened read session: expected record, err=%v", openedRead.Err())
	}
	_ = openedRead.Close()

	if _, err := client.Basins.List(ctx, nil); err != nil {
		t.Fatalf("parent list basins: %v", err)
	}
	if _, err := derivedClient.Basins.List(ctx, nil); err != nil {
		t.Fatalf("derived client list basins: %v", err)
	}
	if _, err := derivedClient.Basin("my-basin").Streams.List(ctx, nil); err != nil {
		t.Fatalf("child basin list streams: %v", err)
	}
	if _, err := retryBasin.Streams.List(ctx, nil); err != nil {
		t.Fatalf("parent basin list streams: %v", err)
	}
	if _, err := derivedBasin.Streams.List(ctx, nil); err != nil {
		t.Fatalf("derived basin list streams: %v", err)
	}
	if _, err := derivedBasin.Stream("s").CheckTail(ctx); err != nil {
		t.Fatalf("child stream check tail: %v", err)
	}
	if _, err := baseStream.CheckTail(ctx); err != nil {
		t.Fatalf("parent stream check tail: %v", err)
	}
	if _, err := derivedStream.CheckTail(ctx); err != nil {
		t.Fatalf("derived stream check tail: %v", err)
	}
	if _, err := derivedStream.Append(ctx, input); err != nil {
		t.Fatalf("derived stream append: %v", err)
	}
	if _, err := derivedStream.Read(ctx, readOne); err != nil {
		t.Fatalf("derived stream read: %v", err)
	}
	readSess, err := derivedStream.ReadSession(ctx, readOne)
	if err != nil {
		t.Fatalf("derived stream read session: %v", err)
	}
	defer readSess.Close()
	if !readSess.Next() {
		t.Fatalf("derived stream read session next: err=%v", readSess.Err())
	}
	_ = readSess.Close()

	appendSess, err := derivedStream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatalf("derived stream append session: %v", err)
	}
	defer appendSess.Close()
	if ticket, err := appendSess.Submit(ctx, input); err != nil {
		t.Fatalf("derived stream append session submit: %v", err)
	} else if _, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("derived stream append session ack: %v", err)
	}
	if err := appendSess.Close(); err != nil {
		t.Fatalf("derived stream append session close: %v", err)
	}

	if ticket, err := openedAppend.Submit(ctx, input); err != nil {
		t.Fatalf("already-opened append submit 2: %v", err)
	} else if ack, err := ticket.Ack(ctx); err != nil {
		t.Fatalf("already-opened append ack 2: %v", err)
	} else if ack.Start.SeqNum != 1 {
		t.Fatalf("already-opened append ack 2 seq_num = %d, want 1", ack.Start.SeqNum)
	}
	if err := openedAppend.Close(); err != nil {
		t.Fatalf("already-opened append close: %v", err)
	}

	if _, err := childStreamWithKeyB.Append(ctx, input); err != nil {
		t.Fatalf("child stream with key B append: %v", err)
	}
	if _, err := childStreamReoverridden.Append(ctx, input); err != nil {
		t.Fatalf("child stream re-overridden append: %v", err)
	}
	if _, err := derivedBasin.Stream("retry").CheckTail(ctx); !errors.As(err, new(*ServerError)) {
		t.Fatalf("derived basin retry check tail: expected ServerError, got %v", err)
	}
	if _, err := derivedRetryStream.CheckTail(ctx); !errors.As(err, new(*ServerError)) {
		t.Fatalf("derived stream retry check tail: expected ServerError, got %v", err)
	}

	// Close the server so all active handlers finish before inspecting seen requests.
	srv.Close()

	req := func(method, path, auth, basin, key, cfg string) seenReq {
		return seenReq{
			method:         method,
			path:           path,
			auth:           auth,
			basin:          basin,
			acceptEncoding: wantEncoding,
			encryptionKey:  key,
			streamConfig:   cfg,
		}
	}
	keyAHdr := keyA.headerValue()
	keyBHdr := keyB.headerValue()
	want := []seenReq{
		req(http.MethodPost, "/v1/streams/s/records", "Bearer parent-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodGet, "/v1/streams/inflight/records/tail", "Bearer parent-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/inflight/records/tail", "Bearer parent-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/s/records", "Bearer parent-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodGet, "/v1/basins", "Bearer parent-token", "", "", ""),
		req(http.MethodGet, "/v1/basins", "Bearer client-token", "", "", ""),
		req(http.MethodGet, "/v1/streams", "Bearer client-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams", "Bearer parent-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams", "Bearer basin-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/s/records/tail", "Bearer basin-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/s/records/tail", "Bearer parent-token", "my-basin", "", wantConfigA),
		req(http.MethodGet, "/v1/streams/s/records/tail", "Bearer stream-token", "my-basin", "", wantConfigA),
		req(http.MethodPost, "/v1/streams/s/records", "Bearer stream-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodGet, "/v1/streams/s/records", "Bearer stream-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodGet, "/v1/streams/s/records", "Bearer stream-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodPost, "/v1/streams/s/records", "Bearer stream-token", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodPost, "/v1/streams/s/records", "Bearer stream-token", "my-basin", keyBHdr, wantConfigA),
		req(http.MethodPost, "/v1/streams/s/records", "Bearer stream-token-2", "my-basin", keyAHdr, wantConfigA),
		req(http.MethodGet, "/v1/streams/retry/records/tail", "Bearer basin-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/retry/records/tail", "Bearer basin-token", "my-basin", "", ""),
		req(http.MethodGet, "/v1/streams/retry/records/tail", "Bearer stream-retry-token", "my-basin", "", wantConfigA),
		req(http.MethodGet, "/v1/streams/retry/records/tail", "Bearer stream-retry-token", "my-basin", "", wantConfigA),
	}
	mu.Lock()
	got := slices.Clone(seen)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("requests mismatch:\ngot  (%d): %+v\nwant (%d): %+v", len(got), got, len(want), want)
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("opened %d connections, want 1 shared HTTP/2 connection", got)
	}

	expectClosed := func(name string, err error) {
		t.Helper()
		if !errors.As(err, new(*ClientClosedError)) {
			t.Fatalf("%s: expected ClientClosedError, got %v", name, err)
		}
	}
	expectClosedSessions := func(name string, s *StreamClient) {
		t.Helper()
		appendSess, err := s.AppendSession(ctx, nil)
		if err == nil {
			_ = appendSess.Close()
		}
		expectClosed(name+" AppendSession", err)
		readSess, err := s.ReadSession(ctx, nil)
		if err == nil {
			_ = readSess.Close()
		}
		expectClosed(name+" ReadSession", err)
	}

	if err := derivedClient.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = client.Basins.List(ctx, nil)
	expectClosed("parent client after derived close", err)
	_, err = derivedClient.Basins.List(ctx, nil)
	expectClosed("derived client after derived close", err)
	_, err = derivedBasin.Streams.List(ctx, nil)
	expectClosed("derived basin after derived close", err)
	_, err = derivedStream.CheckTail(ctx)
	expectClosed("derived stream after derived close", err)
	expectClosedSessions("derived stream after derived close", derivedStream)
	_, err = childStreamReoverridden.Read(ctx, readOne)
	expectClosed("re-overridden stream after derived close", err)

	if postClient, err := client.WithAccessToken("after-close"); err != nil {
		t.Fatalf("closed client valid token: %v", err)
	} else {
		_, err = postClient.Basins.List(ctx, nil)
		expectClosed("client derived after close", err)
	}
	if postBasin, err := baseBasin.WithAccessToken("after-close"); err != nil {
		t.Fatalf("closed basin valid token: %v", err)
	} else {
		_, err = postBasin.Streams.List(ctx, nil)
		expectClosed("basin derived after close", err)
	}
	if postStream, err := baseStream.WithAccessToken("after-close"); err != nil {
		t.Fatalf("closed stream valid token: %v", err)
	} else {
		_, err = postStream.CheckTail(ctx)
		expectClosed("stream derived after close", err)
	}

	parentClient, err := New("parent-2", &ClientOptions{Endpoints: &Endpoints{Account: srv.URL, Basin: srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer parentClient.Close()
	dc, err := parentClient.WithAccessToken("dc-2")
	if err != nil {
		t.Fatal(err)
	}
	db, err := parentClient.Basin("my-basin").WithAccessToken("db-2")
	if err != nil {
		t.Fatal(err)
	}
	ds, err := parentClient.Basin("my-basin").Stream("s").WithAccessToken("ds-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := parentClient.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = dc.Basins.List(ctx, nil)
	expectClosed("derived client after parent close", err)
	_, err = db.Streams.List(ctx, nil)
	expectClosed("derived basin after parent close", err)
	_, err = ds.CheckTail(ctx)
	expectClosed("derived stream after parent close", err)
	expectClosedSessions("derived stream after parent close", ds)
}
