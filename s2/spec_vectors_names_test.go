//go:build specvectors

package s2

import (
	"context"
	"testing"
)

type nameVector struct {
	vectorCase
	Basin  string `json:"basin"`
	Expect string `json:"expect"`
}

func (c nameVector) label() string { return c.Rule + " " + c.Basin }

// spec: r1 C9
func TestSpecVectorsNames(t *testing.T) {
	runVectors(t, "names.json", func(t *testing.T, c nameVector) {
		ctx := context.Background()
		client, rec := newRecordingClient(t)

		_, err := client.Basins.Create(ctx, CreateBasinArgs{Basin: BasinName(c.Basin)})
		expectOutcome(t, "Basins.Create", sendOutcome(err, rec), c.Expect)

		_, err = client.Basin(c.Basin).Streams.List(ctx, nil)
		expectOutcome(t, "Basin().Streams.List", sendOutcome(err, rec), c.Expect)
	})
}
