package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

func TestAccountMetricsEstimatedBillableUsage(t *testing.T) {
	hour, day := TimeseriesIntervalHour, TimeseriesIntervalDay
	for _, tc := range []struct {
		name     string
		interval *TimeseriesInterval
	}{
		{name: "default"},
		{name: "hour", interval: &hour},
		{name: "day", interval: &day},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end := time.Unix(1_700_000_000, 0), time.Unix(1_700_003_600, 0)
			wantInterval := TimeseriesIntervalHour
			wantQuery := url.Values{
				"set":   {"estimated-billable-usage"},
				"start": {"1700000000"},
				"end":   {"1700003600"},
			}
			if tc.interval != nil {
				wantInterval = *tc.interval
				wantQuery.Set("interval", string(*tc.interval))
			}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatalf("expected GET, got %s", req.Method)
				}
				if req.URL.Scheme != "http" || req.URL.Host != "account.test" || req.URL.Path != "/v1/metrics" {
					t.Fatalf("unexpected URL: %s", req.URL)
				}
				if req.URL.RawQuery != wantQuery.Encode() {
					t.Fatalf("unexpected query: %s", req.URL.RawQuery)
				}
				body := fmt.Sprintf(`{"values":[
					{"accumulation":{"name":"transfer.writes_standard","unit":"usd","interval":%q,"values":[[1700000000,0.012345]]}},
					{"accumulation":{"name":"total","unit":"usd","interval":%q,"values":[[1700000000,0.012345]]}}
				]}`, wantInterval, wantInterval)
				return jsonResponse(http.StatusOK, "", body), nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:  testEndpoints,
				HTTPClient: &http.Client{Transport: rt},
			})
			response, err := client.Metrics.Account(context.Background(), &AccountMetricsArgs{
				Set:      AccountMetricSetEstimatedBillableUsage,
				Start:    &start,
				End:      &end,
				Interval: tc.interval,
			})
			if err != nil {
				t.Fatalf("account metrics: %v", err)
			}
			if len(response.Values) != 2 {
				t.Fatalf("expected 2 metrics, got %#v", response.Values)
			}
			for i, name := range []string{"transfer.writes_standard", "total"} {
				metric := response.Values[i].Accumulation
				if metric == nil {
					t.Fatalf("expected accumulation metric, got %#v", response.Values[i])
				}
				if metric.Name != name || metric.Unit != MetricUnitUSD || metric.Interval != wantInterval {
					t.Fatalf("unexpected metric: %#v", metric)
				}
				if len(metric.Values) != 1 || !metric.Values[0].Timestamp.Equal(start) || metric.Values[0].Value != 0.012345 {
					t.Fatalf("unexpected samples: %#v", metric.Values)
				}
			}
		})
	}
}

// Unary responses allow up to 8 MiB (above the 2.5 MiB session frame limit),
// so minute-interval metrics over the maximum 90-day range still succeed.
func TestMetricsDecompressesResponsesPastFrameLimit(t *testing.T) {
	const samples = 90 * 24 * 60
	var body strings.Builder
	body.WriteString(`{"values":[{"accumulation":{"name":"reads","unit":"bytes","interval":"minute","values":[`)
	for i := range samples {
		if i > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, "[%d,%d]", 1_700_000_000+60*i, 1_000_000+i)
	}
	body.WriteString(`]}}]}`)
	if body.Len() <= internalframing.MaxDecompressedSize {
		t.Fatalf("response body of %d bytes does not exceed the frame limit", body.Len())
	}

	for _, compression := range []CompressionType{CompressionGzip, CompressionZstd} {
		t.Run(compression.ContentEncoding(), func(t *testing.T) {
			compressed, err := internalframing.Compress([]byte(body.String()), compression)
			if err != nil {
				t.Fatal(err)
			}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp := jsonResponse(http.StatusOK, "", "")
				resp.Header.Set("Content-Encoding", compression.ContentEncoding())
				resp.Body = io.NopCloser(bytes.NewReader(compressed))
				return resp, nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:   testEndpoints,
				HTTPClient:  &http.Client{Transport: rt},
				Compression: compression,
			})
			response, err := client.Metrics.Account(context.Background(), &AccountMetricsArgs{Set: AccountMetricSetAccountOps})
			if err != nil {
				t.Fatalf("account metrics: %v", err)
			}
			if len(response.Values) != 1 || response.Values[0].Accumulation == nil || len(response.Values[0].Accumulation.Values) != samples {
				t.Fatalf("expected %d samples, got %#v", samples, response.Values)
			}
		})
	}
}

// spec: r1 D4
func TestMetricsRejectsMalformedSamples(t *testing.T) {
	for _, sample := range []string{"[-1,1]", "[4294967296,1]", "[1.5,1]", "[1,null]", "[1,1,1]"} {
		t.Run(sample, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"values":[{"gauge":{"name":"storage","unit":"bytes","values":[` + sample + `]}}]}`
				return jsonResponse(http.StatusOK, "", body), nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:  testEndpoints,
				HTTPClient: &http.Client{Transport: rt},
			})
			_, err := client.Metrics.Account(context.Background(), &AccountMetricsArgs{Set: AccountMetricSetActiveBasins})
			var protocolErr *ProtocolError
			if !errors.As(err, &protocolErr) {
				t.Fatalf("got %v, want a ProtocolError", err)
			}
		})
	}
}

func TestMetricSampleJSONRoundTrips(t *testing.T) {
	want := []MetricSample{{Timestamp: time.Unix(1700000000, 0).UTC(), Value: 1.5}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(data) != "[[1700000000,1.5]]" {
		t.Fatalf("marshaled %s, want [[1700000000,1.5]]", data)
	}
	var got []MetricSample
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 1 || !got[0].Timestamp.Equal(want[0].Timestamp) || got[0].Value != want[0].Value {
		t.Fatalf("round trip gave %+v, want %+v", got, want)
	}
}

func TestAccountMetricsSendsEachTokenID(t *testing.T) {
	var query url.Values
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		query = req.URL.Query()
		return jsonResponse(http.StatusOK, "", `{"values":[{"record":{"name":"token","timestamp":60,"fields":{"outcome":"allowed"}}}]}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt},
	})
	resp, err := client.Metrics.Account(context.Background(), &AccountMetricsArgs{
		Set:      AccountMetricSetTokenActivity,
		TokenIDs: []AccessTokenID{"token-a", "token-b"},
	})
	if err != nil {
		t.Fatalf("account metrics: %v", err)
	}
	if got := query["token_id"]; len(got) != 2 || got[0] != "token-a" || got[1] != "token-b" {
		t.Fatalf("token_id query is %q, want [token-a token-b]", got)
	}
	if record := resp.Values[0].Record; record == nil || record.Fields["outcome"] != "allowed" {
		t.Fatalf("unexpected metrics: %+v", resp.Values)
	}
}

// spec: r1 F3
func TestMetricsRejectUnknownSets(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request %s", req.URL)
		return jsonResponse(http.StatusOK, "", `{"values":[]}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt},
	})
	ctx := context.Background()
	_, accountErr := client.Metrics.Account(ctx, &AccountMetricsArgs{Set: "some-future-set"})
	_, basinErr := client.Metrics.Basin(ctx, &BasinMetricsArgs{Basin: "my-basin", Set: "some-future-set"})
	_, streamErr := client.Metrics.Stream(ctx, &StreamMetricsArgs{Basin: "my-basin", Stream: "s", Set: "some-future-set"})
	for name, err := range map[string]error{"account": accountErr, "basin": basinErr, "stream": streamErr} {
		var validationErr *ValidationError
		if !errors.As(err, &validationErr) {
			t.Errorf("%s metrics: got %v, want a ValidationError", name, err)
		}
	}
}

// spec: r1 F2
func TestMetricsSendUnknownIntervalByName(t *testing.T) {
	var interval string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		interval = req.URL.Query().Get("interval")
		return jsonResponse(http.StatusOK, "", `{"values":[]}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt},
	})
	future := TimeseriesInterval("week")
	ctx := context.Background()
	calls := map[string]func() error{
		"account": func() error {
			_, err := client.Metrics.Account(ctx, &AccountMetricsArgs{Set: AccountMetricSetAccountOps, Interval: &future})
			return err
		},
		"basin storage": func() error {
			_, err := client.Metrics.Basin(ctx, &BasinMetricsArgs{Basin: "my-basin", Set: BasinMetricSetStorage, Interval: &future})
			return err
		},
		"stream storage": func() error {
			_, err := client.Metrics.Stream(ctx, &StreamMetricsArgs{Basin: "my-basin", Stream: "s", Set: StreamMetricSetStorage, Interval: &future})
			return err
		},
	}
	for name, call := range calls {
		interval = ""
		if err := call(); err != nil {
			t.Fatalf("%s metrics: %v", name, err)
		}
		if interval != "week" {
			t.Fatalf("%s metrics: interval query is %q, want week", name, interval)
		}
	}
}

// spec: r1 D4
func TestRecordMetricJSONRoundTrips(t *testing.T) {
	data := `{"name":"r","timestamp":60,"fields":{"k":"v"}}`
	var record RecordMetric
	if err := json.Unmarshal([]byte(data), &record); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !record.Timestamp.Equal(time.Unix(60, 0)) {
		t.Fatalf("timestamp is %v, want 60 seconds after the epoch", record.Timestamp)
	}
	out, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != data {
		t.Fatalf("marshaled %s, want %s", out, data)
	}
	for _, bad := range []string{`{"name":"r","timestamp":-1,"fields":{}}`, `{"name":"r","fields":{}}`} {
		if err := json.Unmarshal([]byte(bad), &record); err == nil {
			t.Errorf("unmarshal %s: want an error", bad)
		}
	}
}
