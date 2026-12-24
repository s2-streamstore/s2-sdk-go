package s2

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// BasinClient is a handle for one basin. Get one from [Client.Basin], or
// derive one with [BasinClient.WithAccessToken] or
// [BasinClient.WithRetryConfig]. Use its Streams field to manage the basin's
// streams, and [BasinClient.Stream] to read and append.
type BasinClient struct {
	client             *Client // Reference to parent Client for shared resources
	name               string
	baseURL            string
	accessToken        *secret
	httpClient         *http.Client
	retryConfig        *RetryConfig
	logger             *slog.Logger
	includeBasinHeader bool
	connectionTimeout  time.Duration
	requestTimeout     time.Duration
	compression        CompressionType
	// Set when the basin name is invalid; calls fail with it before sending.
	invalidNameErr error

	// Client for the basin's streams.
	Streams *StreamsClient
}

// Name of the basin.
func (b *BasinClient) Name() string {
	return b.name
}

// WithRetryConfig returns a basin handle that retries with config. Settings
// left unset in config keep this handle's values, and stream handles created
// from the returned handle inherit them. Handles and sessions already opened
// keep their retry settings. It fails with a [ValidationError] if the
// resulting settings are invalid.
func (b *BasinClient) WithRetryConfig(config *RetryConfig) (*BasinClient, error) {
	resolved, err := resolveRetryConfig(b.retryConfig, config)
	if err != nil {
		return nil, basinOp("with_retry_config", BasinName(b.name), true).fail(err, 0)
	}
	derived := *b
	derived.retryConfig = resolved
	derived.Streams = &StreamsClient{basin: &derived}
	return &derived, nil
}

// WithAccessToken returns a basin handle that authenticates with accessToken.
// The returned handle shares the parent client's connections and [Client.Close]
// lifecycle and keeps this handle's other settings. Stream handles created
// from the returned handle inherit the new token and those settings. Existing
// handles and sessions keep their access token. WithAccessToken fails with a
// [ValidationError] if accessToken is empty or not a valid HTTP header value.
func (b *BasinClient) WithAccessToken(accessToken string) (*BasinClient, error) {
	if err := validateAccessToken(accessToken); err != nil {
		return nil, basinOp("with_access_token", BasinName(b.name), true).fail(err, 0)
	}
	return b.withAccessToken(accessToken), nil
}

func (b *BasinClient) withAccessToken(accessToken string) *BasinClient {
	derived := *b
	derived.accessToken = newSecret(accessToken)
	derived.Streams = &StreamsClient{basin: &derived}
	return &derived
}

type rejectTransport struct{ err error }

func (t rejectTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

// basinHeaderValue returns the basin name if includeBasinHeader is true, otherwise empty string.
func (b *BasinClient) basinHeaderValue() string {
	if b.includeBasinHeader {
		return b.name
	}
	return ""
}

// Format keeps the access token out of every fmt verb.
func (b BasinClient) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "s2.BasinClient{name: %q, baseURL: %q}", b.name, b.baseURL)
}
