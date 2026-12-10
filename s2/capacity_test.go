package s2

import (
	"context"
	"math"
	"testing"
)

// spec: r1 D5
func TestAppendSessionKeepsALargeMaxUnackedBytes(t *testing.T) {
	stream := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: new(1)})
	for _, limit := range []uint64{math.MaxInt64 + 1, math.MaxUint64} {
		session, err := stream.AppendSession(context.Background(), &AppendSessionOptions{MaxUnackedBytes: &limit})
		if err != nil {
			t.Fatal(err)
		}
		if got := session.capacity.maxBytes; got != limit {
			t.Errorf("limit %d: session keeps %d", limit, got)
		}
		_ = session.Close()
	}
}
