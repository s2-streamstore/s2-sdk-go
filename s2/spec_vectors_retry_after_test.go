//go:build specvectors

package s2

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type retryAfterVector struct {
	vectorCase
	Values []string `json:"values"`
	Expect *int64   `json:"expect"`
}

// spec: r1 T3
func TestSpecVectorsRetryAfter(t *testing.T) {
	runVectors(t, "retry_after.json", func(t *testing.T, c retryAfterVector) {
		// An ignored header and a zero delay both leave the backoff as is.
		var want time.Duration
		if c.Expect != nil {
			want = time.Duration(*c.Expect) * time.Millisecond
		}
		check := func(source string, header http.Header) {
			t.Helper()
			resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: http.NoBody}
			var serverErr *ServerError
			if !errors.As(parseHTTPError(resp, CompressionNone), &serverErr) {
				t.Fatalf("%s: expected a ServerError", source)
			}
			if serverErr.retryAfter != want {
				t.Errorf("%s: delay %v, want %v", source, serverErr.retryAfter, want)
			}
		}
		check("header", http.Header{http.CanonicalHeaderKey(retryAfterMsHeader): c.Values})

		// Many header APIs return only the first value, so repeated headers
		// also go through a real response.
		if len(c.Values) > 1 {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, v := range c.Values {
					w.Header().Add(retryAfterMsHeader, v)
				}
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()
			resp, err := srv.Client().Get(srv.URL)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			_ = resp.Body.Close()
			check("response", resp.Header)
		}
	})
}
