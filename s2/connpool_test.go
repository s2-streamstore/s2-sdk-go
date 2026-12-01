package s2

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type idleCountingRoundTripper struct {
	idleCloses atomic.Int32
}

func (rt *idleCountingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func (rt *idleCountingRoundTripper) CloseIdleConnections() {
	rt.idleCloses.Add(1)
}

func TestSpreadTransportClosesPoisonedEntryWhenLastSessionEnds(t *testing.T) {
	rt := &idleCountingRoundTripper{}
	pool := newSpreadTransport(func() http.RoundTripper { return rt })

	req, err := http.NewRequest(http.MethodGet, "https://example.com/records", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, capture := capturePoisonHandle(req.Context())
	first, err := pool.RoundTrip(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	second, err := pool.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}

	// Poisoning while streams are open cannot close the connection yet.
	capture.poison()
	before := rt.idleCloses.Load()

	first.Body.Close()
	if got := rt.idleCloses.Load(); got != before {
		t.Fatalf("closed idle connections with a session still open (%d -> %d)", before, got)
	}
	second.Body.Close()
	if got := rt.idleCloses.Load(); got != before+1 {
		t.Fatalf("expected idle connections closed once the last session ended, got %d -> %d", before, got)
	}
	second.Body.Close()
	if got := rt.idleCloses.Load(); got != before+1 {
		t.Fatalf("repeated body close released the session again (%d)", got)
	}
}

// spec: r1 C13a
func TestSpreadTransportOpensAConnectionPer50Requests(t *testing.T) {
	var transports atomic.Int32
	pool := newSpreadTransport(func() http.RoundTripper {
		transports.Add(1)
		return &idleCountingRoundTripper{}
	})
	req, err := http.NewRequest(http.MethodGet, "https://example.com/records", nil)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []io.Closer
	open := func() {
		resp, err := pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, resp.Body)
	}
	for range 50 {
		open()
	}
	if got := transports.Load(); got != 1 {
		t.Fatalf("50 requests used %d connections, want 1", got)
	}
	open()
	if got := transports.Load(); got != 2 {
		t.Fatalf("the 51st request used %d connections, want 2", got)
	}
	// With both connections full, a freed slot is reused before opening
	// another.
	for range 49 {
		open()
	}
	_ = bodies[0].Close()
	open()
	if got := transports.Load(); got != 2 {
		t.Fatalf("a request after a slot freed used %d connections, want 2", got)
	}
	for _, body := range bodies {
		_ = body.Close()
	}
}
