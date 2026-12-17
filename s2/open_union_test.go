package s2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// decodeUnion decodes data into a new T and returns it.
func decodeUnion[T any](t *testing.T, data string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(data), &v); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	return v
}

// spec: r1 F2
func TestOpenUnionsKeepUnknownTags(t *testing.T) {
	for _, data := range []string{`{"some-future-kind":{"x":1}}`, `"some-future-kind"`} {
		t.Run(data, func(t *testing.T) { testOpenUnionsKeepUnknownTag(t, data) })
	}
}

func testOpenUnionsKeepUnknownTag(t *testing.T, data string) {
	// Each case returns the decoded Unknown and whether a known field is set.
	cases := map[string]func(t *testing.T) (string, bool){
		"Metric": func(t *testing.T) (string, bool) {
			v := decodeUnion[Metric](t, data)
			return v.Unknown, v.Scalar != nil || v.Accumulation != nil || v.Gauge != nil || v.Label != nil || v.Record != nil
		},
		"PrivateNet": func(t *testing.T) (string, bool) {
			v := decodeUnion[PrivateNet](t, data)
			return v.Unknown, v.Aws != nil
		},
		"ResourceSet": func(t *testing.T) (string, bool) {
			v := decodeUnion[ResourceSet](t, data)
			return v.Unknown, v.Exact != nil || v.Prefix != nil
		},
		"RetentionPolicy": func(t *testing.T) (string, bool) {
			v := decodeUnion[RetentionPolicy](t, data)
			return v.Unknown, v.Age != nil || v.Infinite != nil
		},
		"PublicNetPolicy": func(t *testing.T) (string, bool) {
			v := decodeUnion[PublicNetPolicy](t, data)
			return v.Unknown, v.Cidrs != nil
		},
		"PrivateNetPolicy": func(t *testing.T) (string, bool) {
			v := decodeUnion[PrivateNetPolicy](t, data)
			return v.Unknown, v.Aws != nil
		},
	}
	for name, decode := range cases {
		t.Run(name, func(t *testing.T) {
			unknown, known := decode(t)
			if unknown != "some-future-kind" {
				t.Fatalf("Unknown is %q, want %q", unknown, "some-future-kind")
			}
			if known {
				t.Fatal("a known field is set")
			}
		})
	}
}

func TestOpenUnionsDecodeKnownTags(t *testing.T) {
	if v := decodeUnion[RetentionPolicy](t, `{"age":60}`); v.Unknown != "" || v.Age == nil || *v.Age != 60 {
		t.Fatalf("got %+v, want age 60", v)
	}
	if v := decodeUnion[RetentionPolicy](t, `{"infinite":{}}`); v.Unknown != "" || v.Infinite == nil {
		t.Fatalf("got %+v, want infinite", v)
	}
	if v := decodeUnion[ResourceSet](t, `{"prefix":""}`); v.Unknown != "" || v.Prefix == nil || *v.Prefix != "" {
		t.Fatalf("got %+v, want an empty prefix", v)
	}
}

// A union with an unknown kind, or with no kind or two kinds set, fails before
// anything is sent.
//
// spec: r1 F2
func TestUnknownUnionVariantsCannotBeSent(t *testing.T) {
	unknownRetention := &RetentionPolicy{Unknown: "some-future-kind"}
	cases := map[string]func(c *Client) error{
		"create stream": func(c *Client) error {
			_, err := c.Basin("my-basin").Streams.Create(context.Background(), CreateStreamArgs{
				Stream: "s",
				Config: &StreamConfig{RetentionPolicy: unknownRetention},
			})
			return err
		},
		"reconfigure stream": func(c *Client) error {
			_, err := c.Basin("my-basin").Streams.Reconfigure(context.Background(), ReconfigureStreamArgs{
				Stream: "s",
				Config: StreamReconfiguration{RetentionPolicy: unknownRetention},
			})
			return err
		},
		"stream handle": func(c *Client) error {
			_, err := c.Basin("my-basin").StreamWithOptions("s", &StreamOptions{
				StreamConfig: &StreamConfig{RetentionPolicy: unknownRetention},
			})
			return err
		},
		"issue access token": func(c *Client) error {
			_, err := c.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{
				ID:    "token",
				Scope: AccessTokenScope{Basins: &ResourceSet{Unknown: "some-future-kind"}},
			})
			return err
		},
		"create stream with two retention kinds": func(c *Client) error {
			_, err := c.Basin("my-basin").Streams.Create(context.Background(), CreateStreamArgs{
				Stream: "s",
				Config: &StreamConfig{RetentionPolicy: &RetentionPolicy{Age: new(uint64(60)), Infinite: &InfiniteRetention{}}},
			})
			return err
		},
		"issue access token with two resource set kinds": func(c *Client) error {
			_, err := c.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{
				ID:    "token",
				Scope: AccessTokenScope{Basins: &ResourceSet{Exact: new("my-basin"), Prefix: new("my-")}},
			})
			return err
		},
		"create network policy with an unknown private net": func(c *Client) error {
			_, err := c.NetworkPolicies.Create(context.Background(), CreateNetworkPolicyArgs{
				Slug:   "policy",
				Policy: NetworkPolicy{PrivateNet: &PrivateNetPolicy{Unknown: "some-future-kind"}},
			})
			return err
		},
		"create network policy with an unknown public net": func(c *Client) error {
			_, err := c.NetworkPolicies.Create(context.Background(), CreateNetworkPolicyArgs{
				Slug:   "policy",
				Policy: NetworkPolicy{PublicNet: &PublicNetPolicy{Unknown: "some-future-kind"}},
			})
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				return jsonResponse(http.StatusOK, "", `{}`), nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:  testEndpoints,
				HTTPClient: &http.Client{Transport: rt},
			})
			err := call(client)
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("got %v, want a ValidationError", err)
			}
			// The two-kind cases must fail on their own check, not another.
			twoKinds := name == "create stream with two retention kinds" || name == "issue access token with two resource set kinds"
			if twoKinds && !strings.Contains(validationErr.Message, "must set exactly one of") {
				t.Fatalf("got %q, want the exactly-one-kind error", validationErr.Message)
			}
		})
	}
}

func TestOpenUnionsRejectMalformedValues(t *testing.T) {
	for _, data := range []string{`{}`, `{"age":1,"infinite":{}}`, `{"a":1,"b":2}`, `{"age":null}`, `{"age": null }`, `"infinite"`, `1`} {
		var v RetentionPolicy
		if err := json.Unmarshal([]byte(data), &v); err == nil {
			t.Errorf("unmarshal %s: got %+v, want an error", data, v)
		}
	}
}
