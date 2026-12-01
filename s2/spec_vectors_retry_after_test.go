//go:build specvectors

package s2

import (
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
		check := func(source string, header http.Header) {
			t.Helper()
			delay, ok := parseRetryAfter(header)
			switch {
			case c.Expect == nil && ok:
				t.Errorf("%s: applied %v, want the header ignored", source, delay)
			case c.Expect != nil && (!ok || delay != time.Duration(*c.Expect)*time.Millisecond):
				t.Errorf("%s: got %v (applied %v), want %dms", source, delay, ok, *c.Expect)
			}
		}
		check("parser", http.Header{http.CanonicalHeaderKey(retryAfterMsHeader): c.Values})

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
			resp, err := http.Get(srv.URL)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			_ = resp.Body.Close()
			check("response", resp.Header)
		}
	})
}
