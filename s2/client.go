package s2

import (
	"context"
	"crypto/tls"
	"errors"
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

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

const (
	defaultRequestTimeout    = 5 * time.Second
	defaultConnectionTimeout = 3 * time.Second
	defaultTCPKeepAlive      = 30 * time.Second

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

// Options for [New] and [FromEnv].
type ClientOptions struct {
	// Account and basin endpoints. Defaults to S2 Cloud: "a.s2.dev" and
	// "{basin}.b.s2.dev".
	Endpoints *Endpoints
	// HTTP client used for unary requests. RequestTimeout and
	// ConnectionTimeout still apply to each unary request, and so does the
	// client's own Timeout, if set. Sessions reuse its transport's TLS and
	// proxy settings, but not its Timeout.
	// If nil, unary calls share the SDK's HTTP/2 connection pool with
	// sessions, which connects directly and doesn't use
	// http.DefaultTransport or proxy environment variables.
	HTTPClient *http.Client
	// Retry configuration.
	RetryConfig *RetryConfig
	// Get SDK level logs.
	Logger *slog.Logger
	// Timeout for the server to respond, timed from when a request has a
	// connection. On a unary call it covers the whole response, plus Wait on
	// a read. On a session it lasts until the response begins, and on an
	// append session it also bounds each acknowledgement. Each attempt gets
	// its own timeout. Must be positive. Defaults to 5 seconds.
	RequestTimeout *time.Duration
	// Timeout for establishing a connection, including any proxy CONNECT
	// and, for HTTPS, the TLS handshake. Must be positive.
	// Defaults to 3 seconds.
	ConnectionTimeout *time.Duration
	// Compression algorithm for request bodies and for responses. The client
	// asks for responses in this algorithm, or uncompressed with
	// CompressionNone, and fails a response in any other encoding.
	// Defaults to CompressionNone (no compression).
	Compression CompressionType
}

// Client is the entry point to the S2 API for one account. Create one with
// [New] or [FromEnv], and call [Client.Close] when done with it. Its fields
// group the account-level operations, and [Client.Basin] returns a handle for
// working with one basin.
type Client struct {
	accessToken        *secret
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

// secret is an access token. Client and BasinClient hold it as a *secret so
// that fmt never prints it. When a verb doesn't fit a field, such as %s on a
// pointer, fmt prints the field again with %v and skips Format methods. That
// prints the fields of a struct the pointer points to, but prints a pointer to
// a string as an address.
type secret string

func newSecret(value string) *secret {
	s := secret(value)
	return &s
}

func (s *secret) reveal() string { return string(*s) }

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

var (
	newClientOp = opScope{operation: "new_client", readOnly: true}
	fromEnvOp   = opScope{operation: "from_env", readOnly: true}
)

// New creates a client that authenticates with accessToken. It fails with
// a [ValidationError] if the token is empty or not a valid HTTP header
// value, or if any option is invalid.
func New(accessToken string, opts *ClientOptions) (*Client, error) {
	return newClient(accessToken, opts, newClientOp)
}

func newClient(accessToken string, opts *ClientOptions, op opScope) (*Client, error) {
	if err := validateAccessToken(accessToken); err != nil {
		return nil, op.fail(err, 0)
	}
	if opts == nil {
		opts = &ClientOptions{}
	}
	requestTimeout := defaultRequestTimeout
	if opts.RequestTimeout != nil {
		requestTimeout = *opts.RequestTimeout
	}
	if requestTimeout <= 0 {
		return nil, op.fail(newValidationError(fmt.Sprintf("RequestTimeout must be positive, got %v", requestTimeout)), 0)
	}
	connectionTimeout := defaultConnectionTimeout
	if opts.ConnectionTimeout != nil {
		connectionTimeout = *opts.ConnectionTimeout
	}
	if connectionTimeout <= 0 {
		return nil, op.fail(newValidationError(fmt.Sprintf("ConnectionTimeout must be positive, got %v", connectionTimeout)), 0)
	}
	switch opts.Compression {
	case CompressionNone, CompressionGzip, CompressionZstd:
	default:
		return nil, op.fail(newValidationError(fmt.Sprintf("unknown Compression %d", opts.Compression)), 0)
	}
	retryConfig, err := resolveRetryConfig(defaultRetryConfig, opts.RetryConfig)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	endpoints := defaultEndpoints
	if opts.Endpoints != nil {
		endpoints = *opts.Endpoints
	}
	resolved, err := endpoints.resolve()
	if err != nil {
		return nil, op.fail(err, 0)
	}

	life := newClientLifecycle()

	// Without a caller's HTTP client, unary calls share the session pool, so
	// both follow its connection rules (spec C13).
	var streamingProxy proxyConfig
	var streamingTLSConfig *tls.Config
	var httpClient *http.Client
	if opts.HTTPClient != nil {
		// Work on a copy so the caller's client is never modified (spec C10).
		clientCopy := *opts.HTTPClient
		httpClient = &clientCopy
		baseTransport := httpClient.Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		// Sessions carry over the TLS and proxy settings of the caller's
		// transport so they reach the same endpoints.
		if t, ok := baseTransport.(*http.Transport); ok {
			if t.TLSClientConfig != nil {
				streamingTLSConfig = t.TLSClientConfig.Clone()
			}
			streamingProxy = proxyConfigFromTransport(t)
		}
		httpClient.Transport = userAgentRoundTripper{
			base:      baseTransport,
			userAgent: defaultUserAgent(),
		}
	}
	streamingClient := createStreamingClient(connectionTimeout, streamingTLSConfig, streamingProxy, life)
	if httpClient == nil {
		httpClient = &http.Client{Transport: streamingClient.Transport}
	}

	c := &Client{
		accessToken:        newSecret(accessToken),
		baseURL:            resolved.account.baseURL(""),
		httpClient:         httpClient,
		streamingClient:    streamingClient,
		makeBasinBaseURL:   resolved.basin.baseURL,
		retryConfig:        retryConfig,
		logger:             opts.Logger,
		includeBasinHeader: !resolved.basin.basinPlaceholder,
		connectionTimeout:  connectionTimeout,
		requestTimeout:     requestTimeout,
		compression:        opts.Compression,
		life:               life,
	}

	c.attachSubclients()
	return c, nil
}

func (c *Client) attachSubclients() {
	c.AccessTokens = &AccessTokensClient{client: c}
	c.Basins = &BasinsClient{client: c}
	c.Metrics = &MetricsClient{client: c}
	c.Locations = &LocationsClient{client: c}
	c.NetworkPolicies = &NetworkPoliciesClient{client: c}
}

// WithRetryConfig returns a client that retries with config. Settings left
// unset in config keep this client's values. The returned client shares this
// client's connections, and closing either one closes both. Handles and
// sessions already opened keep their retry settings. It fails with a
// [ValidationError] if the resulting settings are invalid.
func (c *Client) WithRetryConfig(config *RetryConfig) (*Client, error) {
	resolved, err := resolveRetryConfig(c.retryConfig, config)
	if err != nil {
		return nil, accountOp("with_retry_config", true).fail(err, 0)
	}
	derived := *c
	derived.retryConfig = resolved
	derived.attachSubclients()
	return &derived, nil
}

// WithAccessToken returns a client that authenticates with accessToken. Other
// settings keep this client's values. The returned client shares this
// client's connections, and closing either one closes both. Handles and
// sessions already opened keep their access token. It fails with a
// [ValidationError] if accessToken is empty or not a valid HTTP header value.
func (c *Client) WithAccessToken(accessToken string) (*Client, error) {
	if err := validateAccessToken(accessToken); err != nil {
		return nil, accountOp("with_access_token", true).fail(err, 0)
	}
	derived := *c
	derived.accessToken = newSecret(accessToken)
	derived.attachSubclients()
	return &derived, nil
}

func createStreamingClient(connectionTimeout time.Duration, tlsConfig *tls.Config, proxy proxyConfig, life *clientLifecycle) *http.Client {
	return &http.Client{
		Transport: userAgentRoundTripper{
			base:      newStreamingTransport(connectionTimeout, tlsConfig, proxy, life),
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
		dialer:      &net.Dialer{Timeout: connectionTimeout, KeepAlive: defaultTCPKeepAlive},
		tlsConfig:   tlsConfig,
	}

	dialPlain := life.trackDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.dial(ctx, schemeHTTP, network, addr)
	})
	dialForTLS := life.trackDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.dial(ctx, schemeHTTPS, network, addr)
	})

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
	// Handshake here so dial, proxy CONNECT, and TLS share one
	// ConnectionTimeout, and so a server that does not negotiate h2 fails with
	// ConnectError instead of falling back to HTTP/1.1.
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

	return newH2PoolTransport(dialContext, dialTLSContext)
}

// FromEnv creates a client from the S2_ACCESS_TOKEN, S2_ACCOUNT_ENDPOINT and
// S2_BASIN_ENDPOINT environment variables, with other settings from opts.
// Empty variables count as unset. It fails with a [ValidationError] if
// S2_ACCESS_TOKEN is unset, if only one endpoint variable is set, or if
// opts also sets Endpoints while the endpoint variables are set.
func FromEnv(opts *ClientOptions) (*Client, error) {
	token := os.Getenv(envAccessToken)
	if token == "" {
		return nil, fromEnvOp.fail(newValidationError(envAccessToken+" must be set"), 0)
	}
	endpoints, err := endpointsFromEnv()
	if err != nil {
		return nil, fromEnvOp.fail(err, 0)
	}
	var merged ClientOptions
	if opts != nil {
		merged = *opts
	}
	if endpoints != nil {
		if merged.Endpoints != nil {
			return nil, fromEnvOp.fail(newValidationError("Endpoints must not be set when "+envAccountEndpoint+" and "+envBasinEndpoint+" are set"), 0)
		}
		merged.Endpoints = endpoints
	}
	return newClient(token, &merged, fromEnvOp)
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
		// Every SDK request advertises its compression setting.
		compression, _ := internalframing.ParseContentEncoding(req.Header.Get("Accept-Encoding"))
		apiErr := parseHTTPError(resp, compression)
		if errors.Is(context.Cause(req.Context()), errRequestTimedOut) {
			if capture, ok := req.Context().Value(poisonCaptureKey{}).(*poisonCapture); ok {
				capture.poison()
			}
		}
		return nil, apiErr
	}
	return resp, err
}

func (rt userAgentRoundTripper) CloseIdleConnections() {
	if closer, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func defaultUserAgent() string {
	return userAgent(moduleVersion)
}

// userAgent is the User-Agent for a module version such as "v0.29.0". The
// version leaves out the "v", as the other S2 SDKs do.
func userAgent(version string) string {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	// A replaced or workspace module reports "(devel)", which is not a valid
	// product version.
	if version == "" || strings.HasPrefix(version, "(") {
		version = "dev"
	}
	return fmt.Sprintf("s2-sdk-go/%s (%s)", version, runtime.Version())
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

// Close closes the client. It aborts every session opened from
// the client, fails calls in progress with [AbortedError], and closes the
// connections the client opened, without waiting on network I/O. Later calls
// and sessions on the client or its handles fail with [ClientClosedError].
// Close always returns nil, and calling it again does nothing.
//
// Connections of a caller-supplied ClientOptions.HTTPClient belong to the
// caller and stay open.
func (c *Client) Close() error {
	c.life.close()
	if c.streamingClient != nil {
		c.streamingClient.CloseIdleConnections()
	}
	return nil
}

// Format keeps the access token out of every fmt verb, including %+v and %#v,
// which would otherwise print unexported fields.
func (c Client) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "s2.Client{baseURL: %q}", c.baseURL)
}
