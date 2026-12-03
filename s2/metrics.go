package s2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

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
}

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

// Metrics client.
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
	if err := validateMetricsInterval(args.Interval); err != nil {
		return nil, err
	}
	return m.fetchMetrics(ctx, op, fmt.Sprintf("%s/metrics", m.client.baseURL), string(args.Set), args.Start, args.End, args.Interval)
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
	if err := validateMetricsInterval(args.Interval); err != nil {
		return nil, err
	}
	if args.Set == BasinMetricSetStorage && args.Interval != nil && *args.Interval != "" && *args.Interval != TimeseriesIntervalHour {
		return nil, newValidationError("basin storage metrics only support hour interval")
	}
	endpoint := fmt.Sprintf("%s/metrics/%s", m.client.baseURL, url.PathEscape(args.Basin))
	return m.fetchMetrics(ctx, op, endpoint, string(args.Set), args.Start, args.End, args.Interval)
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
	if err := validateMetricsInterval(args.Interval); err != nil {
		return nil, err
	}
	if args.Set == StreamMetricSetStorage && args.Interval != nil && *args.Interval != "" && *args.Interval != TimeseriesIntervalMinute {
		return nil, newValidationError("stream storage metrics only support minute interval")
	}
	endpoint := fmt.Sprintf("%s/metrics/%s/%s",
		m.client.baseURL,
		url.PathEscape(args.Basin),
		url.PathEscape(args.Stream),
	)
	return m.fetchMetrics(ctx, op, endpoint, string(args.Set), args.Start, args.End, args.Interval)
}

func (m *MetricsClient) fetchMetrics(ctx context.Context, op opScope, endpoint string, set string, start, end *time.Time, interval *TimeseriesInterval) (*MetricSetResponse, error) {
	if set == "" {
		return nil, newValidationError("metrics set must be provided")
	}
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
	rawQuery := q.Encode()

	return withRetries(ctx, op, m.client.retryConfig, m.client.logger, func(ctx context.Context) (*MetricSetResponse, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, newValidationError(fmt.Sprintf("cannot create request: %v", err))
		}

		req.Header.Set("Authorization", "Bearer "+m.client.accessToken)
		req.Header.Set("Content-Type", "application/json")
		if encoding := m.client.compression.AcceptEncoding(); encoding != "" {
			req.Header.Set("Accept-Encoding", encoding)
		}
		req.URL.RawQuery = rawQuery

		resp, err := m.client.httpClient.Do(req)
		if err != nil {
			if timeoutErr, ok := asRequestTimeout(ctx, err); ok {
				return nil, timeoutErr
			}
			return nil, transportError(err, "request")
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, parseHTTPError(resp)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			if timeoutErr, ok := asRequestTimeout(ctx, err); ok {
				return nil, timeoutErr
			}
			return nil, makeConnectionLostError(err, "response body read")
		}
		body, err = decompressResponseBody(resp, body)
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

func validateMetricsInterval(interval *TimeseriesInterval) error {
	if interval == nil || *interval == "" {
		return nil
	}
	switch *interval {
	case TimeseriesIntervalMinute, TimeseriesIntervalHour, TimeseriesIntervalDay:
		return nil
	default:
		return newValidationError(fmt.Sprintf("invalid metrics interval: %q", *interval))
	}
}
