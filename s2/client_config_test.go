package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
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

func TestClient_DefaultHTTPTransport(t *testing.T) {
	const requestTimeout = 17 * time.Second
	client := newTestClient(t, &ClientOptions{
		RequestTimeout:    requestTimeout,
		ConnectionTimeout: 11 * time.Second,
	})
	defaultTransport := http.DefaultTransport.(*http.Transport)
	if client.httpClient.Timeout != requestTimeout {
		t.Fatalf("expected request timeout %s, got %s", requestTimeout, client.httpClient.Timeout)
	}

	userAgentTransport, ok := client.httpClient.Transport.(userAgentRoundTripper)
	if !ok {
		t.Fatalf("expected user-agent transport, got %T", client.httpClient.Transport)
	}

	transport, ok := userAgentTransport.base.(*http.Transport)
	if !ok {
		t.Fatalf("expected HTTP transport, got %T", userAgentTransport.base)
	}
	if transport == http.DefaultTransport {
		t.Fatal("expected the default transport to be cloned")
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected HTTP/2 attempts to be enabled")
	}
	if transport.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost {
		t.Fatalf("expected %d idle connections per host, got %d", defaultMaxIdleConnsPerHost, transport.MaxIdleConnsPerHost)
	}
	if transport.MaxIdleConns != defaultTransport.MaxIdleConns {
		t.Fatalf("expected default global idle connection limit %d, got %d", defaultTransport.MaxIdleConns, transport.MaxIdleConns)
	}
	if transport.IdleConnTimeout != defaultTransport.IdleConnTimeout {
		t.Fatalf("expected default idle connection timeout %s, got %s", defaultTransport.IdleConnTimeout, transport.IdleConnTimeout)
	}
	if transport.DialContext == nil {
		t.Fatal("expected a configured dialer")
	}
}

func TestUnaryHTTPTransport_FallsBackForCustomDefault(t *testing.T) {
	var nilTransport *http.Transport
	testCases := []struct {
		name string
		base http.RoundTripper
	}{
		{name: "custom round tripper", base: &stubRoundTripper{}},
		{name: "typed nil transport", base: nilTransport},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			transport := newUnaryHTTPTransport(tc.base, 11*time.Second)

			if transport.DialContext == nil {
				t.Fatal("expected a configured dialer")
			}
			if !transport.ForceAttemptHTTP2 {
				t.Fatal("expected HTTP/2 attempts to be enabled")
			}
			if transport.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost {
				t.Fatalf("expected %d idle connections per host, got %d", defaultMaxIdleConnsPerHost, transport.MaxIdleConnsPerHost)
			}
		})
	}
}

func TestClient_CustomHTTPClientPreserved(t *testing.T) {
	customTransport := &stubRoundTripper{}
	customClient := &http.Client{
		Transport: customTransport,
		Timeout:   23 * time.Second,
	}

	client := newTestClient(t, &ClientOptions{
		HTTPClient:        customClient,
		RequestTimeout:    time.Second,
		ConnectionTimeout: time.Second,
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
		{"negative request timeout", ClientOptions{RequestTimeout: -time.Second}},
		{"negative connection timeout", ClientOptions{ConnectionTimeout: -time.Second}},
		{"unknown compression", ClientOptions{Compression: CompressionType(9)}},
		{"negative max attempts", ClientOptions{RetryConfig: &RetryConfig{MaxAttempts: -1}}},
		{"min delay above the default max", ClientOptions{RetryConfig: &RetryConfig{MinBaseDelay: Ptr(2 * time.Second)}}},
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
	_, err := client.Basin("my-basin").Stream("s").AppendSession(context.Background(), &AppendSessionOptions{
		RetryConfig: &RetryConfig{MinBaseDelay: Ptr(2 * time.Second)},
	})
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("append session with min delay above the client's max: expected ValidationError, got %v", err)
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
		RetryConfig: &RetryConfig{MaxAttempts: 5, MinBaseDelay: Ptr(time.Duration(0)), MaxBaseDelay: Ptr(time.Duration(0))},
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

func TestClient_CompressesJSONRequests(t *testing.T) {
	var gotContentEncoding, gotAcceptEncoding string
	var gotBody []byte
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotContentEncoding = req.Header.Get("Content-Encoding")
		gotAcceptEncoding = req.Header.Get("Accept-Encoding")
		var err error
		gotBody, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"name":"my-basin","scope":"aws:us-east-1","state":"active"}`)),
			Request:    req,
		}, nil
	})
	client := newTestClient(t, &ClientOptions{
		HTTPClient:  &http.Client{Transport: rt},
		Compression: CompressionZstd,
	})
	if _, err := client.Basins.Create(context.Background(), CreateBasinArgs{Basin: "my-basin"}); err != nil {
		t.Fatalf("create basin: %v", err)
	}
	if gotContentEncoding != "zstd" || gotAcceptEncoding != "zstd" {
		t.Fatalf("expected Content-Encoding=zstd Accept-Encoding=zstd, got %q / %q", gotContentEncoding, gotAcceptEncoding)
	}
	decompressed, err := internalframing.Decompress(gotBody, internalframing.CompressionZstd)
	if err != nil || !bytes.Contains(decompressed, []byte(`"my-basin"`)) {
		t.Fatalf("expected valid zstd JSON body, err=%v body=%q", err, decompressed)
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
		RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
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

func TestClientFormattingRedactsAccessToken(t *testing.T) {
	client, err := New("secret-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	basin := client.Basin("my-basin")
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%d", "%x", "%q"} {
		for name, value := range map[string]any{"client": client, "*client": *client, "basin": basin, "*basin": *basin} {
			if out := fmt.Sprintf(verb, value); strings.Contains(out, "secret-token") || strings.Contains(out, fmt.Sprintf("%x", "secret-token")) {
				t.Errorf("%s with %s leaks the token: %s", name, verb, out)
			}
		}
	}
}

func TestCallerInputsAreReadOnce(t *testing.T) {
	age := int64(100)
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
	delay := time.Millisecond
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  hc,
		RetryConfig: &RetryConfig{MaxAttempts: 2, MinBaseDelay: &delay, MaxBaseDelay: &delay},
	})
	delay = time.Hour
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
	if !regexp.MustCompile(`^s2-sdk-go/[^\s/()]+$`).MatchString(got) {
		t.Fatalf("User-Agent %q, want s2-sdk-go/<version>", got)
	}
}
