package s2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestListCallsRejectInvalidFilters(t *testing.T) {
	cases := map[string]func(c *Client) error{
		"basin prefix with an uppercase letter": func(c *Client) error {
			_, err := c.Basins.List(context.Background(), &ListBasinsArgs{Prefix: "bAsin"})
			return err
		},
		"basin prefix starting with a hyphen": func(c *Client) error {
			_, err := c.Basins.List(context.Background(), &ListBasinsArgs{Prefix: "-basin"})
			return err
		},
		"basin start_after over 48 bytes": func(c *Client) error {
			_, err := c.Basins.List(context.Background(), &ListBasinsArgs{StartAfter: strings.Repeat("a", 49)})
			return err
		},
		"stream prefix with a NUL byte": func(c *Client) error {
			_, err := c.Basin("my-basin").Streams.List(context.Background(), &ListStreamsArgs{Prefix: "a\x00"})
			return err
		},
		"stream start_after over 512 bytes": func(c *Client) error {
			_, err := c.Basin("my-basin").Streams.List(context.Background(), &ListStreamsArgs{StartAfter: strings.Repeat("a", 513)})
			return err
		},
		"access token prefix over 96 bytes": func(c *Client) error {
			_, err := c.AccessTokens.List(context.Background(), &ListAccessTokensArgs{Prefix: strings.Repeat("a", 97)})
			return err
		},
		"access token start_after with a NUL byte": func(c *Client) error {
			_, err := c.AccessTokens.List(context.Background(), &ListAccessTokensArgs{StartAfter: "a\x00"})
			return err
		},
		"network policy prefix with a dot": func(c *Client) error {
			_, err := c.NetworkPolicies.List(context.Background(), &ListNetworkPoliciesArgs{Prefix: "a.b"})
			return err
		},
		"network policy start_after over 96 bytes": func(c *Client) error {
			_, err := c.NetworkPolicies.List(context.Background(), &ListNetworkPoliciesArgs{StartAfter: strings.Repeat("a", 97)})
			return err
		},
		"list all basins with an invalid prefix": func(c *Client) error {
			for _, err := range c.Basins.ListAll(context.Background(), &ListAllBasinsArgs{Prefix: "Basin"}) {
				return err
			}
			return nil
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected request %s", req.URL)
				return jsonResponse(http.StatusOK, "", `{}`), nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:  testEndpoints,
				HTTPClient: &http.Client{Transport: rt},
			})
			var validationErr *ValidationError
			err := call(client)
			if !errors.As(err, &validationErr) {
				t.Fatalf("got %v, want a ValidationError", err)
			}
			if !strings.HasPrefix(err.Error(), "list_") {
				t.Fatalf("error %q does not name its operation", err)
			}
		})
	}
}

func TestListCallsSendValidFilters(t *testing.T) {
	var queries []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		queries = append(queries, req.URL.RawQuery)
		return jsonResponse(http.StatusOK, "", `{"has_more":false}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt},
	})
	ctx := context.Background()
	if _, err := client.Basins.List(ctx, &ListBasinsArgs{Prefix: "a-", StartAfter: strings.Repeat("a", 48)}); err != nil {
		t.Fatalf("list basins: %v", err)
	}
	if _, err := client.Basin("my-basin").Streams.List(ctx, &ListStreamsArgs{Prefix: "a/b.c", StartAfter: strings.Repeat("a", 512)}); err != nil {
		t.Fatalf("list streams: %v", err)
	}
	if _, err := client.AccessTokens.List(ctx, &ListAccessTokensArgs{Prefix: "a.b", StartAfter: strings.Repeat("a", 96)}); err != nil {
		t.Fatalf("list access tokens: %v", err)
	}
	if _, err := client.NetworkPolicies.List(ctx, &ListNetworkPoliciesArgs{Prefix: "Policy_a-1", StartAfter: strings.Repeat("a", 96)}); err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	if len(queries) != 4 {
		t.Fatalf("sent %d requests, want 4", len(queries))
	}
}

// ListAll sends the last name of each page back as start_after, so a long name
// must pass both the list filter check and the stream name check.
// spec: r1 M7
func TestStreamsWithLongNamesCanBeListedAndDeleted(t *testing.T) {
	long := strings.Repeat("a", 512)
	var requests []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		startAfter := req.URL.Query().Get("start_after")
		requests = append(requests, req.Method+" "+req.URL.Path+" "+startAfter)
		if req.Method == http.MethodDelete {
			return jsonResponse(http.StatusAccepted, "", ""), nil
		}
		name, hasMore := long, "true"
		if startAfter == long {
			name, hasMore = "b", "false"
		}
		return jsonResponse(http.StatusOK, "", `{"streams":[{"name":"`+name+`","created_at":"2024-01-01T00:00:00Z"}],"has_more":`+hasMore+`}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt},
	})
	streams := client.Basin("my-basin").Streams
	for stream, err := range streams.ListAll(context.Background(), nil) {
		if err != nil {
			t.Fatalf("list all streams: %v", err)
		}
		if err := streams.Delete(context.Background(), stream.Name); err != nil {
			t.Fatalf("delete stream: %v", err)
		}
	}
	want := []string{
		"GET /v1/streams ",
		"DELETE /v1/streams/" + long + " ",
		"GET /v1/streams " + long,
		"DELETE /v1/streams/b ",
	}
	if !slices.Equal(requests, want) {
		t.Fatalf("got requests %q, want %q", requests, want)
	}
}
