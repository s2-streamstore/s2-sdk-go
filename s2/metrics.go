package s2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Arguments for [MetricsClient.Account].
type AccountMetricsArgs struct {
	// Metric set to return.
	Set AccountMetricSet `json:"set"`
	// Start of the time range, inclusive, if applicable for the metric set.
	// Time ranges may span at most 90 days.
	Start *time.Time `json:"start,omitempty"`
	// End of the time range, exclusive, if applicable for the metric set.
	End *time.Time `json:"end,omitempty"`
	// Interval to aggregate over for timeseries metric sets.
	Interval *TimeseriesInterval `json:"interval,omitempty"`
	// Access token IDs. Between 1 and 50 are required for
	// [AccountMetricSetTokenActivity].
	TokenIDs []AccessTokenID `json:"token_id,omitempty"`
}

// Arguments for [MetricsClient.Basin].
type BasinMetricsArgs struct {
	//  Basin name.
	Basin string `json:"basin"`
	// Metric set to return.
	Set BasinMetricSet `json:"set"`
	// Start of the time range, inclusive, if applicable for the metric set.
	// Time ranges may span at most 90 days.
	Start *time.Time `json:"start,omitempty"`
	// End of the time range, exclusive, if applicable for the metric set.
	End *time.Time `json:"end,omitempty"`
	// Interval to aggregate over for timeseries metric sets.
	Interval *TimeseriesInterval `json:"interval,omitempty"`
}

// Arguments for [MetricsClient.Stream].
type StreamMetricsArgs struct {
	// Basin name.
	Basin string `json:"basin"`
	// Stream name.
	Stream string `json:"stream"`
	// Metric set to return.
	Set StreamMetricSet `json:"set"`
	// Start of the time range, inclusive, if applicable for the metric set.
	// Time ranges may span at most 90 days.
	Start *time.Time `json:"start,omitempty"`
	// End of the time range, exclusive, if applicable for the metric set.
	End *time.Time `json:"end,omitempty"`
	// Interval to aggregate over for timeseries metric sets.
	Interval *TimeseriesInterval `json:"interval,omitempty"`
}

// MetricsClient gets account, basin and stream metrics.
// Use it through Client.Metrics.
type MetricsClient struct {
	client *Client
}

// Account returns an account metric set.
// Start and End must be at or after 1970-01-01T00:00:00Z and before
// 2106-02-07T06:28:16Z, or the call fails with a [ValidationError].
func (m *MetricsClient) Account(ctx context.Context, args *AccountMetricsArgs) (*MetricSetResponse, error) {
	op := accountOp("get_account_metrics", true).on(m.client)
	resp, err := m.account(ctx, op, args)
	return resp, op.fail(err, 0)
}

func (m *MetricsClient) account(ctx context.Context, op opScope, args *AccountMetricsArgs) (*MetricSetResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		return nil, newValidationError("account metrics args cannot be nil")
	}
	if err := validateMetricSet(args.Set, AccountMetricSetActiveBasins, AccountMetricSetAccountOps, AccountMetricSetEstimatedBillableUsage, AccountMetricSetTokenActivity); err != nil {
		return nil, err
	}
	// Token IDs are checked like any other, so a bad one fails before a
	// request.
	for _, id := range args.TokenIDs {
		if err := validateAccessTokenID(id); err != nil {
			return nil, err
		}
	}
	return m.fetchMetrics(ctx, op, fmt.Sprintf("%s/metrics", m.client.baseURL), string(args.Set), args.Start, args.End, args.Interval, args.TokenIDs)
}

// Basin returns a basin metric set.
// Start and End must be at or after 1970-01-01T00:00:00Z and before
// 2106-02-07T06:28:16Z, or the call fails with a [ValidationError].
func (m *MetricsClient) Basin(ctx context.Context, args *BasinMetricsArgs) (*MetricSetResponse, error) {
	op := accountOp("get_basin_metrics", true).on(m.client)
	if args != nil {
		op.basin = args.Basin
	}
	resp, err := m.basin(ctx, op, args)
	return resp, op.fail(err, 0)
}

func (m *MetricsClient) basin(ctx context.Context, op opScope, args *BasinMetricsArgs) (*MetricSetResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		return nil, newValidationError("basin metrics args cannot be nil")
	}
	if err := validateBasinName(BasinName(args.Basin)); err != nil {
		return nil, err
	}
	if err := validateMetricSet(args.Set, BasinMetricSetStorage, BasinMetricSetAppendOps, BasinMetricSetReadOps, BasinMetricSetReadThroughput, BasinMetricSetAppendThroughput, BasinMetricSetBasinOps); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/metrics/%s", m.client.baseURL, url.PathEscape(args.Basin))
	return m.fetchMetrics(ctx, op, endpoint, string(args.Set), args.Start, args.End, args.Interval, nil)
}

// Stream returns a stream metric set.
// Start and End must be at or after 1970-01-01T00:00:00Z and before
// 2106-02-07T06:28:16Z, or the call fails with a [ValidationError].
func (m *MetricsClient) Stream(ctx context.Context, args *StreamMetricsArgs) (*MetricSetResponse, error) {
	op := accountOp("get_stream_metrics", true).on(m.client)
	if args != nil {
		op.basin, op.stream = args.Basin, args.Stream
	}
	resp, err := m.stream(ctx, op, args)
	return resp, op.fail(err, 0)
}

func (m *MetricsClient) stream(ctx context.Context, op opScope, args *StreamMetricsArgs) (*MetricSetResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		return nil, newValidationError("stream metrics args cannot be nil")
	}
	if err := validateBasinName(BasinName(args.Basin)); err != nil {
		return nil, err
	}
	if err := validateStreamName(StreamName(args.Stream)); err != nil {
		return nil, err
	}
	if err := validateMetricSet(args.Set, StreamMetricSetStorage); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/metrics/%s/%s",
		m.client.baseURL,
		url.PathEscape(args.Basin),
		url.PathEscape(args.Stream),
	)
	return m.fetchMetrics(ctx, op, endpoint, string(args.Set), args.Start, args.End, args.Interval, nil)
}

func (m *MetricsClient) fetchMetrics(ctx context.Context, op opScope, endpoint string, set string, start, end *time.Time, interval *TimeseriesInterval, tokenIDs []AccessTokenID) (*MetricSetResponse, error) {
	// Snapshot query parameters before retries so caller mutations have no effect (spec C10).
	q := url.Values{}
	q.Set("set", set)
	for _, param := range []struct {
		name string
		time *time.Time
	}{{"start", start}, {"end", end}} {
		if param.time == nil {
			continue
		}
		secs, err := metricsTimestamp(param.name, *param.time)
		if err != nil {
			return nil, err
		}
		q.Set(param.name, strconv.FormatUint(uint64(secs), 10))
	}
	if interval != nil && *interval != "" {
		q.Set("interval", string(*interval))
	}
	for _, id := range tokenIDs {
		q.Add("token_id", string(id))
	}
	rawQuery := q.Encode()

	return withRetries(ctx, op, m.client.retryConfig, m.client.logger, func(ctx context.Context) (*MetricSetResponse, error) {
		reqCtx, done := withRequestTimeout(ctx, m.client.requestTimeout, m.client.connectionTimeout)
		defer done()
		// Lets a server_draining, hot_server, or timeout retire the
		// connection (spec T6c, T7).
		reqCtx, connection := capturePoisonHandle(reqCtx)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, newValidationError(fmt.Sprintf("cannot create request: %v", err))
		}

		req.Header.Set("Authorization", "Bearer "+m.client.accessToken.reveal())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", m.client.compression.AcceptEncoding())
		req.URL.RawQuery = rawQuery

		resp, err := m.client.httpClient.Do(req)
		if err != nil {
			if timeoutErr := requestTimeoutError(reqCtx, err, "request", m.client.requestTimeout, m.client.connectionTimeout); timeoutErr != nil {
				if shouldRetireConnection(timeoutErr) {
					connection.poison()
				}
				return nil, timeoutErr
			}
			if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
				connection.poison()
				return nil, timeoutErr
			}
			return nil, transportError(reqCtx, err, "request")
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			apiErr := parseHTTPError(resp, m.client.compression)
			if shouldRetireConnection(apiErr) || errors.Is(context.Cause(reqCtx), errRequestTimedOut) {
				connection.poison()
			}
			return nil, apiErr
		}
		// Checked before reading, like every other call, so a bad encoding
		// fails at once instead of after a body that may stall.
		if err := checkResponseEncoding(resp.Header, m.client.compression); err != nil {
			return nil, err
		}

		body, err := readUnaryResponseBody(resp.Body)
		if err != nil {
			if errors.Is(err, errUnaryResponseTooLarge) {
				return nil, makeProtocolError(err, "response body read")
			}
			if timeoutErr := requestTimeoutError(reqCtx, err, "request", m.client.requestTimeout, m.client.connectionTimeout); timeoutErr != nil {
				if shouldRetireConnection(timeoutErr) {
					connection.poison()
				}
				return nil, timeoutErr
			}
			if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
				connection.poison()
				return nil, timeoutErr
			}
			return nil, makeConnectionLostError(err, "response body read")
		}
		body, err = decompressResponseBody(resp, body, m.client.compression)
		if err != nil {
			return nil, err
		}

		var result MetricSetResponse
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, makeProtocolError(err, "metrics response body decode")
		}

		return &result, nil
	})
}

// metricsTimestamp returns t in whole Unix seconds, dropping any fraction of a
// second.
func metricsTimestamp(name string, t time.Time) (uint32, error) {
	secs := t.Unix()
	if secs < 0 || secs > math.MaxUint32 {
		return 0, newValidationError(fmt.Sprintf("metrics %s must be at or after %s and before %s", name,
			time.Unix(0, 0).UTC().Format(time.RFC3339), time.Unix(math.MaxUint32+1, 0).UTC().Format(time.RFC3339)))
	}
	return uint32(secs), nil
}

// validateMetricSet fails if set is not one of known. Metric sets are only
// sent, never returned, so they are closed (spec F3).
func validateMetricSet[S ~string](set S, known ...S) error {
	if !slices.Contains(known, set) {
		return newValidationError(fmt.Sprintf("unrecognized metric set %q", set))
	}
	return nil
}
