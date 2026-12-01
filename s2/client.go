package s2

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRequestTimeout      = 5 * time.Second
	defaultConnectionTimeout   = 3 * time.Second
	defaultTCPKeepAlive        = 30 * time.Second
	defaultMaxIdleConnsPerHost = 32

	// HTTP/2 transport settings
	http2MaxReadFrameSize  = 1<<24 - 1 // HTTP/2's maximum; net/http ignores larger values
	http2MaxHeaderListSize = 10 * 1024 * 1024
	// Spec C13b: ping after 20 s without a frame; drop the connection if no
	// ack arrives within 10 s.
	http2ReadIdleTimeout  = 20 * time.Second
	http2PingTimeout      = 10 * time.Second
	http2WriteByteTimeout = 30 * time.Second
	// Closes streaming connections that stay idle, including ones already
	// removed from the pool after reconnect advice.
	http2IdleConnTimeout = 90 * time.Second
)

type ClientOptions struct {
	// Account and basin endpoints. Defaults to S2 Cloud: "a.s2.dev" and
	// "{basin}.b.s2.dev".
	Endpoints *Endpoints
	// HTTP client used for unary requests.
	HTTPClient *http.Client
	// Retry configuration.
	RetryConfig *RetryConfig
	// Get SDK level logs.
	Logger *slog.Logger
	// Overall timeout for HTTP requests. Must not be negative.
	// Defaults to 5 seconds.
	RequestTimeout time.Duration
	// Timeout for establishing TCP connections. Must not be negative.
	// For streaming HTTPS requests, this also includes the TLS handshake.
	// Defaults to 3 seconds.
	ConnectionTimeout time.Duration
	// Compression algorithm for request bodies.
	// Defaults to CompressionNone (no compression).
	Compression CompressionType
}

type Client struct {
	accessToken        string
	baseURL            string
	httpClient         *http.Client
	streamingClient    *http.Client
	makeBasinBaseURL   func(basin string) string
	retryConfig        *RetryConfig
	logger             *slog.Logger
	includeBasinHeader bool
	requestTimeout     time.Duration
	connectionTimeout  time.Duration
	compression        CompressionType
	life               *clientLifecycle

	// Client for access tokens.
	AccessTokens *AccessTokensClient
	// Client for basins.
	Basins *BasinsClient
	// Client for metrics.
	Metrics *MetricsClient
	// Client for locations.
	Locations *LocationsClient
	// Client for network policies.
	NetworkPolicies *NetworkPoliciesClient
}

func validateAccessToken(token string) error {
	if token == "" {
		return newValidationError("access token cannot be empty")
	}
	// Reject control bytes (including CR, LF, NUL) invalid in HTTP header values (spec C1).
	for i := range len(token) {
		b := token[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return newValidationError("access token contains characters invalid in an HTTP header value")
		}
	}
	return nil
}

// New creates a client that authenticates with accessToken. It fails with
// a [ValidationError] if the token is empty or not a valid HTTP header
// value, or if any option is invalid.
func New(accessToken string, opts *ClientOptions) (*Client, error) {
	if err := validateAccessToken(accessToken); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &ClientOptions{}
	}
	if opts.RequestTimeout < 0 {
		return nil, newValidationError("RequestTimeout must not be negative")
	}
	if opts.ConnectionTimeout < 0 {
		return nil, newValidationError("ConnectionTimeout must not be negative")
	}
	switch opts.Compression {
	case CompressionNone, CompressionGzip, CompressionZstd:
	default:
		return nil, newValidationError(fmt.Sprintf("unknown Compression %d", opts.Compression))
	}
	retryConfig, err := resolveRetryConfig(DefaultRetryConfig, opts.RetryConfig)
	if err != nil {
		return nil, err
	}
	endpoints := defaultEndpoints
	if opts.Endpoints != nil {
		endpoints = *opts.Endpoints
	}
	resolved, err := endpoints.resolve()
	if err != nil {
		return nil, err
	}

	connectionTimeout := opts.ConnectionTimeout
	if connectionTimeout == 0 {
		connectionTimeout = defaultConnectionTimeout
	}
	requestTimeout := opts.RequestTimeout
	if requestTimeout == 0 {
		requestTimeout = defaultRequestTimeout
	}

	life := newClientLifecycle()

	// Work on a copy so the caller's client is never modified (spec C10).
	var httpClient *http.Client
	if opts.HTTPClient != nil {
		clientCopy := *opts.HTTPClient
		httpClient = &clientCopy
	} else {
		httpClient = &http.Client{
			Timeout:   requestTimeout,
			Transport: newUnaryHTTPTransport(http.DefaultTransport, connectionTimeout, life),
		}
	}
	baseTransport := httpClient.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	// Streaming uses its own HTTP/2 transport; carry over the TLS and proxy
	// settings of a user-provided transport so it reaches the same endpoints.
	var streamingTLSConfig *tls.Config
	var streamingProxy proxyConfig
	if t, ok := baseTransport.(*http.Transport); ok && opts.HTTPClient != nil {
		streamingTLSConfig = t.TLSClientConfig
		streamingProxy = proxyConfigFromTransport(t)
	}
	httpClient.Transport = userAgentRoundTripper{
		base:      baseTransport,
		userAgent: defaultUserAgent(),
	}

	c := &Client{
		accessToken:        accessToken,
		baseURL:            resolved.account.baseURL(""),
		httpClient:         httpClient,
		streamingClient:    createStreamingClient(connectionTimeout, streamingTLSConfig, streamingProxy, life),
		makeBasinBaseURL:   resolved.basin.baseURL,
		retryConfig:        retryConfig,
		logger:             opts.Logger,
		includeBasinHeader: !resolved.basin.basinPlaceholder,
		connectionTimeout:  connectionTimeout,
		requestTimeout:     requestTimeout,
		compression:        opts.Compression,
		life:               life,
	}

	c.AccessTokens = &AccessTokensClient{client: c}
	c.Basins = &BasinsClient{client: c}
	c.Metrics = &MetricsClient{client: c}
	c.Locations = &LocationsClient{client: c}
	c.NetworkPolicies = &NetworkPoliciesClient{client: c}

	return c, nil
}

func newUnaryHTTPTransport(base http.RoundTripper, connectionTimeout time.Duration, life *clientLifecycle) *http.Transport {
	transport, ok := base.(*http.Transport)
	if ok && transport != nil {
		// Preserve the base transport's proxy, TLS, connection-pooling, and timeout settings.
		transport = transport.Clone()
	} else {
		// http.DefaultTransport is replaceable, so its concrete type is not guaranteed.
		transport = &http.Transport{}
	}

	transport.DialContext = life.trackDial((&net.Dialer{
		Timeout:   connectionTimeout,
		KeepAlive: defaultTCPKeepAlive,
	}).DialContext)
	// A replaced http.DefaultTransport may bring its own TLS dialer.
	// DialTLSContext takes priority over the deprecated DialTLS.
	dialTLS := transport.DialTLS //nolint:staticcheck // a replaced DefaultTransport may still set it
	if transport.DialTLSContext == nil && dialTLS != nil {
		transport.DialTLSContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			return dialTLS(network, addr)
		}
	}
	if transport.DialTLSContext != nil {
		transport.DialTLSContext = life.trackTLSDial(transport.DialTLSContext)
	}
	transport.TLSHandshakeTimeout = connectionTimeout
	transport.ForceAttemptHTTP2 = true
	transport.MaxIdleConnsPerHost = defaultMaxIdleConnsPerHost
	h2 := http.HTTP2Config{}
	if transport.HTTP2 != nil {
		h2 = *transport.HTTP2
	}
	h2.SendPingTimeout = http2ReadIdleTimeout
	h2.PingTimeout = http2PingTimeout
	transport.HTTP2 = &h2
	return transport
}

type schemeAwareTransport struct {
	https *http.Transport
	h2c   *http.Transport
}

func (t *schemeAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == schemeHTTP {
		return t.h2c.RoundTrip(req)
	}
	return t.https.RoundTrip(req)
}

func (t *schemeAwareTransport) CloseIdleConnections() {
	t.https.CloseIdleConnections()
	t.h2c.CloseIdleConnections()
}

func createStreamingClient(connectionTimeout time.Duration, tlsConfig *tls.Config, proxy proxyConfig, life *clientLifecycle) *http.Client {
	newTransport := func() http.RoundTripper {
		return newStreamingTransport(connectionTimeout, tlsConfig, proxy, life)
	}

	return &http.Client{
		Transport: userAgentRoundTripper{
			base:      newSpreadTransport(newTransport),
			userAgent: defaultUserAgent(),
		},
		Timeout: 0, // No timeout for streaming
	}
}

func newStreamingTransport(connectionTimeout time.Duration, tlsConfig *tls.Config, proxy proxyConfig, life *clientLifecycle) http.RoundTripper {
	if tlsConfig != nil {
		tlsConfig = tlsConfig.Clone()
	}
	dialer := &streamingDialer{
		proxyConfig: proxy,
		dialer:      &net.Dialer{Timeout: connectionTimeout},
		tlsConfig:   tlsConfig,
	}

	dialPlain := life.trackDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.dial(ctx, schemeHTTP, network, addr)
	})
	dialForTLS := life.trackDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.dial(ctx, schemeHTTPS, network, addr)
	})

	// The receive windows keep net/http's defaults, 4 MiB per stream and
	// 1 GiB per connection, so a connection's full set of paused read sessions
	// can't stall the rest (spec C13d).
	newHTTP2Config := func() *http.HTTP2Config {
		return &http.HTTP2Config{
			MaxReadFrameSize:            http2MaxReadFrameSize,
			SendPingTimeout:             http2ReadIdleTimeout,
			PingTimeout:                 http2PingTimeout,
			WriteByteTimeout:            http2WriteByteTimeout,
			StrictMaxConcurrentRequests: false,
		}
	}
	dialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, connectionTimeout)
		defer cancel()
		conn, err := dialPlain(dialCtx, network, addr)
		if err != nil {
			if ctx.Err() == nil {
				return nil, &ConnectError{Message: err.Error(), cause: err}
			}
			return nil, err
		}
		return conn, nil
	}
	// Handshake here rather than via TLSClientConfig so that dial, proxy and
	// TLS share one ConnectionTimeout, and so that a server that does not
	// negotiate h2 is rejected instead of net/http falling back to HTTP/1.1.
	dialTLSContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, connectionTimeout)
		defer cancel()

		wrapConnectErr := func(err error) error {
			if ctx.Err() == nil {
				return &ConnectError{Message: err.Error(), cause: err}
			}
			return err
		}

		conn, err := dialForTLS(dialCtx, network, addr)
		if err != nil {
			return nil, wrapConnectErr(err)
		}
		cfg := &tls.Config{}
		if tlsConfig != nil {
			cfg = tlsConfig.Clone()
		}
		if cfg.ServerName == "" {
			if host, _, err := net.SplitHostPort(addr); err == nil {
				cfg.ServerName = host
			} else {
				cfg.ServerName = addr
			}
		}
		cfg.NextProtos = []string{"h2"}
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			conn.Close()
			return nil, wrapConnectErr(err)
		}
		if proto := tlsConn.ConnectionState().NegotiatedProtocol; proto != "h2" {
			tlsConn.Close()
			return nil, wrapConnectErr(fmt.Errorf("server at %s did not negotiate HTTP/2 (got %q)", addr, proto))
		}
		return tlsConn, nil
	}

	// Each pooled transport carries one HTTP/2 connection (spreadTransport
	// adds transports as sessions grow), so limit it to a single dial; without
	// this, net/http dials once per concurrent request during a cold start.
	h2cProtocols := new(http.Protocols)
	h2cProtocols.SetUnencryptedHTTP2(true)
	h2cTransport := &http.Transport{
		Protocols:              h2cProtocols,
		HTTP2:                  newHTTP2Config(),
		MaxResponseHeaderBytes: http2MaxHeaderListSize,
		IdleConnTimeout:        http2IdleConnTimeout,
		MaxConnsPerHost:        1,
		DialContext:            dialContext,
	}

	httpsProtocols := new(http.Protocols)
	httpsProtocols.SetHTTP2(true)
	httpsTransport := &http.Transport{
		Protocols:              httpsProtocols,
		HTTP2:                  newHTTP2Config(),
		MaxResponseHeaderBytes: http2MaxHeaderListSize,
		IdleConnTimeout:        http2IdleConnTimeout,
		MaxConnsPerHost:        1,
		TLSClientConfig:        tlsConfig,
		DialTLSContext:         dialTLSContext,
	}

	return &schemeAwareTransport{https: httpsTransport, h2c: h2cTransport}
}

// FromEnv creates a client from the S2_ACCESS_TOKEN, S2_ACCOUNT_ENDPOINT and
// S2_BASIN_ENDPOINT environment variables, with other settings from opts.
// Empty variables count as unset. It fails with a [ValidationError] if
// S2_ACCESS_TOKEN is unset, if only one endpoint variable is set, or if
// opts also sets Endpoints while the endpoint variables are set.
func FromEnv(opts *ClientOptions) (*Client, error) {
	token := os.Getenv(envAccessToken)
	if token == "" {
		return nil, newValidationError(envAccessToken + " must be set")
	}
	endpoints, err := EndpointsFromEnv()
	if err != nil {
		return nil, err
	}
	var merged ClientOptions
	if opts != nil {
		merged = *opts
	}
	if endpoints != nil {
		if merged.Endpoints != nil {
			return nil, newValidationError("Endpoints must not be set when " + envAccountEndpoint + " and " + envBasinEndpoint + " are set")
		}
		merged.Endpoints = endpoints
	}
	return New(token, &merged)
}

// Create a new BasinClient.
func (c *Client) Basin(name string) *BasinClient {
	basin := &BasinClient{
		client:             c,
		name:               name,
		accessToken:        c.accessToken,
		httpClient:         c.httpClient,
		retryConfig:        c.retryConfig,
		logger:             c.logger,
		includeBasinHeader: c.includeBasinHeader,
		connectionTimeout:  c.connectionTimeout,
		requestTimeout:     c.requestTimeout,
		compression:        c.compression,
	}

	// The name becomes part of the request host, so an invalid one could send
	// requests and the access token to another host. Calls through this
	// handle fail with the ValidationError instead (spec C9).
	if err := validateBasinName(BasinName(name)); err != nil {
		basin.invalidNameErr = err
		basin.baseURL = "https://invalid-basin-name.invalid/v1"
		basin.httpClient = &http.Client{Transport: rejectTransport{err: err}}
	} else {
		basin.baseURL = c.makeBasinBaseURL(name)
	}

	basin.Streams = &StreamsClient{basin: basin}
	return basin
}

type userAgentRoundTripper struct {
	base      http.RoundTripper
	userAgent string
}

func (rt userAgentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCtx := req.Clone(req.Context())
	reqCtx.Header.Set("User-Agent", rt.userAgent)
	reqCtx.Header.Set("s2-attempt", strconv.Itoa(attemptFromContext(req.Context())))
	resp, err := rt.base.RoundTrip(reqCtx)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// S2 never redirects. Fail here, below http.Client's redirect policy
		// (which may be the caller's), so headers such as s2-encryption-key
		// are never forwarded to the redirect target.
		return nil, parseHTTPError(resp)
	}
	return resp, err
}

func (rt userAgentRoundTripper) CloseIdleConnections() {
	if closer, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func defaultUserAgent() string {
	ver := strings.TrimSpace(moduleVersion)
	if ver == "" {
		ver = "dev"
	}
	return fmt.Sprintf("s2-sdk-go/%s (%s)", ver, runtime.Version())
}

var moduleVersion = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/s2-streamstore/s2-sdk-go" {
				return dep.Version
			}
		}
	}
	return ""
}()

// Close closes the client (spec C12). It aborts every session opened from
// the client, fails calls in progress with [AbortedError], and closes the
// connections the client opened, without waiting on network I/O. Later calls
// and sessions on the client or its handles fail with [ClientClosedError].
// Close always returns nil, and calling it again does nothing.
//
// Connections of a caller-supplied ClientOptions.HTTPClient belong to the
// caller and stay open.
func (c *Client) Close() error {
	c.life.close()
	return nil
}

// Format keeps the access token out of every fmt verb, including %+v and %#v,
// which would otherwise print unexported fields (spec L3).
func (c Client) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "s2.Client{baseURL: %q}", c.baseURL)
}
