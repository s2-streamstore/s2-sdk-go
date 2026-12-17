//go:build specvectors

package s2

import (
	"context"
	"encoding/hex"
	"iter"
	"slices"
	"testing"
	"time"
)

type batcherStateVector struct {
	vectorCase
	Options struct {
		LingerMs int `json:"linger_ms"`
	} `json:"options"`
	Steps []struct {
		Op           string   `json:"op"`
		BodyHex      string   `json:"body_hex"`
		Expect       string   `json:"expect"`
		BodiesHex    []string `json:"bodies_hex"`
		IfCancelSafe []string `json:"if_cancel_safe"`
	} `json:"steps"`
}

// spec: r1 A5b
func TestSpecVectorsBatcherState(t *testing.T) {
	runVectors(t, "batcher_state.json", func(t *testing.T, c batcherStateVector) {
		linger := time.Duration(c.Options.LingerMs) * time.Millisecond
		// A buffered channel keeps every record Batch hasn't received, and a
		// receive Batch withdraws from takes nothing, so the channel is a
		// source that can be resumed after withdrawal: if_cancel_safe applies.
		source := make(chan AppendRecord, len(c.Steps))
		batches, err := Batch(context.Background(), source, &BatchingOptions{Linger: &linger})
		if err != nil {
			t.Fatal(err)
		}
		next, stop := iter.Pull2(batches)
		defer stop()

		// left drains the source, after giving any receive Batch has
		// pending time to take a record.
		left := func() []string {
			time.Sleep(20 * time.Millisecond)
			var bodies []string
			for {
				select {
				case record := <-source:
					bodies = append(bodies, hex.EncodeToString(record.Body))
				default:
					return bodies
				}
			}
		}
		for i, step := range c.Steps {
			switch step.Op {
			case "offer":
				body, err := hex.DecodeString(step.BodyHex)
				if err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				source <- AppendRecord{Body: body}
				switch step.Expect {
				case "":
				case "unconsumed":
					if got := left(); !slices.Equal(got, []string{step.BodyHex}) {
						t.Fatalf("step %d: source holds %v, want [%s]", i, got, step.BodyHex)
					}
				default:
					t.Fatalf("step %d: unknown expect %q", i, step.Expect)
				}
			case "expect_batch":
				batch, err, ok := next()
				if !ok || err != nil {
					t.Fatalf("step %d: got no batch (ok=%v, err=%v)", i, ok, err)
				}
				var got []string
				for _, record := range batch.Records {
					got = append(got, hex.EncodeToString(record.Body))
				}
				if !slices.Equal(got, step.BodiesHex) {
					t.Fatalf("step %d: batch %v, want %v", i, got, step.BodiesHex)
				}
			case "stop":
				// Like breaking out of range: returns once iteration has.
				stop()
			case "expect_source":
				if got := left(); !slices.Equal(got, step.IfCancelSafe) {
					t.Fatalf("step %d: source holds %v, want %v", i, got, step.IfCancelSafe)
				}
			default:
				t.Fatalf("step %d: unknown op %q", i, step.Op)
			}
		}
	})
}
