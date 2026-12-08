package s2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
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
	// Non-empty unknown variants stay comparable by value with struct literals,
	// and exported open-union structs have no unexported fields (keeping go-cmp
	// working without IgnoreUnexported).
	if got := decodeUnion[RetentionPolicy](t, `{"future":{}}`); got != (RetentionPolicy{Unknown: "future"}) {
		t.Fatalf("decoded unknown variant %+v != literal %+v", got, RetentionPolicy{Unknown: "future"})
	}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[ResourceSet](),
		reflect.TypeFor[RetentionPolicy](),
		reflect.TypeFor[PublicNetPolicy](),
		reflect.TypeFor[PrivateNetPolicy](),
		reflect.TypeFor[PrivateNet](),
		reflect.TypeFor[Metric](),
	} {
		for i := range typ.NumField() {
			if !typ.Field(i).IsExported() {
				t.Errorf("%s has unexported field %s", typ.Name(), typ.Field(i).Name)
			}
		}
	}
	// An empty-string unknown tag decodes and cannot be re-sent (spec F2).
	for _, data := range []string{`""`, `{"":{}}`} {
		v := decodeUnion[RetentionPolicy](t, data)
		_, err := json.Marshal(v)
		var validation *ValidationError
		if !errors.As(err, &validation) {
			t.Errorf("marshal decoded %s: got %v, want ValidationError", data, err)
		}
	}
}
