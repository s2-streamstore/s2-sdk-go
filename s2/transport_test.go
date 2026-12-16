package s2

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// net/http would otherwise fall back to HTTP/1.1 when the server negotiates no
// ALPN protocol, and a streaming request on HTTP/1.1 hangs: the server waits for
// the request body to end while the client waits for acks.
func TestStreamingTransportRejectsNonHTTP2Server(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("server received %s request", r.Proto)
	}))
	srv.TLS = &tls.Config{NextProtos: []string{}} // non-nil so httptest leaves it empty
	srv.StartTLS()
	defer srv.Close()

	rt := newStreamingTransport(2*time.Second, &tls.Config{InsecureSkipVerify: true}, nil)
	defer closeIdleConnections(rt)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := rt.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("expected error, got %s response", resp.Proto)
	}
}

// Sessions that start concurrently on one pooled transport must share a single
// connection (one dial, and all streams multiplexed on it) rather than each
// dialing their own.
func TestStreamingTransportCoalescesConcurrentDials(t *testing.T) {
	const n = 12
	release := make(chan struct{})
	var inflight, peak, accepted atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inflight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepted.Add(1)
		}
	}
	srv.TLS = &tls.Config{
		NextProtos: []string{"h2"},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			time.Sleep(100 * time.Millisecond) // widen the window where all dials are in flight
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	rt := newStreamingTransport(5*time.Second, &tls.Config{InsecureSkipVerify: true}, nil)
	defer closeIdleConnections(rt)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for inflight.Load() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	wg.Wait()

	if got := accepted.Load(); got != 1 {
		t.Errorf("server accepted %d connections, want 1", got)
	}
	if got := peak.Load(); got != n {
		t.Errorf("peak concurrent streams %d, want %d", got, n)
	}
}

func newHTTP2TLSServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			http.Error(w, "expected HTTP/2", http.StatusHTTPVersionNotSupported)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func trustingTransport(servers ...*httptest.Server) *http.Transport {
	roots := x509.NewCertPool()
	for _, server := range servers {
		roots.AddCert(server.Certificate())
	}
	return &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
}

func streamingGet(t *testing.T, client *Client, target string) error {
	t.Helper()
	// The streaming client has no timeout; fail fast instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.streamingClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %s", resp.Status)
	}
	return nil
}

func TestStreamingClientUsesUserTLSConfig(t *testing.T) {
	server := newHTTP2TLSServer(t)

	transport := trustingTransport(server)
	transport.Proxy = func(*http.Request) (*url.URL, error) {
		return nil, errors.New("sessions must connect directly without calling Proxy")
	}
	client := newTestClient(t, &ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	defer client.Close()
	if err := streamingGet(t, client, server.URL); err != nil {
		t.Fatalf("streaming request with user TLS config failed: %v", err)
	}

	// Without the user's roots the test certificate is not trusted.
	defaultClient := newTestClient(t, nil)
	defer defaultClient.Close()
	err := streamingGet(t, defaultClient, server.URL)
	var connectErr *ConnectError
	var certErr *tls.CertificateVerificationError
	if !errors.As(err, &connectErr) || !errors.As(err, &certErr) {
		t.Fatalf("expected ConnectError wrapping CertificateVerificationError, got %T: %v", err, err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var leaked, requests atomic.Int32
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(s2EncryptionKeyHeader) != "" {
			leaked.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	target.EnableHTTP2 = true
	target.StartTLS()
	t.Cleanup(target.Close)
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	t.Cleanup(origin.Close)

	key, err := NewEncryptionKeyFromBytes([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	newStream := func(policy AppendRetryPolicy) *StreamClient {
		transport := trustingTransport(origin, target)
		t.Cleanup(transport.CloseIdleConnections)
		client := newTestClient(t, &ClientOptions{
			Endpoints:  &Endpoints{Account: origin.URL, Basin: origin.URL},
			HTTPClient: &http.Client{Transport: transport},
			RetryConfig: &RetryConfig{
				MaxAttempts:       new(3),
				MinBaseDelay:      new(time.Millisecond),
				MaxBaseDelay:      new(time.Millisecond),
				AppendRetryPolicy: policy,
			},
		})
		t.Cleanup(func() { _ = client.Close() })
		stream, err := client.Basin("test-basin").StreamWithOptions("test", &StreamOptions{EncryptionKey: &key})
		if err != nil {
			t.Fatal(err)
		}
		return stream
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	assertRedirectError := func(name string, err error) {
		t.Helper()
		var s2Err *ServerError
		if !errors.As(err, &s2Err) || s2Err.Status != http.StatusTemporaryRedirect {
			t.Errorf("%s: expected ServerError with status 307, got %v", name, err)
		}
		if got := requests.Swap(0); got != 1 {
			t.Errorf("%s: expected 1 request, got %d", name, got)
		}
	}
	stream := newStream(AppendRetryPolicyAll)
	_, err = stream.Read(ctx, &ReadOptions{Count: new(uint64(1))})
	assertRedirectError("read", err)

	for _, policy := range []AppendRetryPolicy{AppendRetryPolicyAll, AppendRetryPolicyNoSideEffects} {
		_, err = newStream(policy).Append(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("hello")}}})
		assertRedirectError("append "+string(policy), err)
	}

	session, err := stream.ReadSession(ctx, &ReadOptions{Count: new(uint64(1))})
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	defer session.Close()
	if session.Next() {
		t.Fatal("unexpected record")
	}
	assertRedirectError("read session", session.Err())

	if got := leaked.Load(); got != 0 {
		t.Fatalf("encryption key sent to redirect target %d times", got)
	}
}
