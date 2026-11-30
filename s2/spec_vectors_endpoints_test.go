//go:build specvectors

package s2

import (
	"context"
	"os"
	"testing"
)

type endpointVector struct {
	vectorCase
	Endpoints   map[string]string `json:"endpoints"`
	Env         map[string]string `json:"env"`
	AccessToken *string           `json:"access_token"`
	Basin       string            `json:"basin"`
	Expect      struct {
		AccountOrigin string `json:"account_origin"`
		BasinOrigin   string `json:"basin_origin"`
		S2BasinHeader bool   `json:"s2_basin_header"`
		Error         string `json:"error"`
	} `json:"expect"`
}

// spec: r1 C1, C3
func TestSpecVectorsEndpoints(t *testing.T) {
	runVectors(t, "endpoints.json", func(t *testing.T, c endpointVector) {
		for _, key := range []string{envAccessToken, envAccountEndpoint, envBasinEndpoint} {
			t.Setenv(key, "")
			os.Unsetenv(key)
		}
		// The environment is the only place the SDK parses endpoint strings.
		env := c.Env
		if c.Endpoints != nil {
			env = map[string]string{envAccessToken: "token"}
			if v, ok := c.Endpoints["account"]; ok {
				env[envAccountEndpoint] = v
			}
			if v, ok := c.Endpoints["basin"]; ok {
				env[envBasinEndpoint] = v
			}
		}
		for key, value := range env {
			t.Setenv(key, value)
		}

		rec := &requestRecorder{}
		var client *Client
		err := catchPanic(func() {
			switch {
			case env != nil:
				client = NewFromEnvironment(rec.clientOptions())
			case c.AccessToken != nil:
				client = New(*c.AccessToken, rec.clientOptions())
			default:
				client = New("token", rec.clientOptions())
			}
		})
		if c.Expect.Error != "" {
			expectOutcome(t, "construction", openOutcome(err), c.Expect.Error)
			return
		}
		if err != nil {
			t.Fatalf("construction: %v", err)
		}

		ctx := context.Background()
		_, _ = client.Basins.List(ctx, nil)
		_, _ = client.Basin(c.Basin).Streams.List(ctx, nil)
		reqs := rec.take()
		if len(reqs) != 2 {
			t.Fatalf("sent %d requests, want 2", len(reqs))
		}
		if got := origin(reqs[0].URL.Scheme, reqs[0].URL.Host); got != c.Expect.AccountOrigin {
			t.Errorf("account origin: got %s, want %s", got, c.Expect.AccountOrigin)
		}
		if got := origin(reqs[1].URL.Scheme, reqs[1].URL.Host); got != c.Expect.BasinOrigin {
			t.Errorf("basin origin: got %s, want %s", got, c.Expect.BasinOrigin)
		}
		if got := reqs[1].Header.Get("s2-basin") != ""; got != c.Expect.S2BasinHeader {
			t.Errorf("s2-basin header sent: got %v, want %v", got, c.Expect.S2BasinHeader)
		}
	})
}

func origin(scheme, host string) string { return scheme + "://" + host }
