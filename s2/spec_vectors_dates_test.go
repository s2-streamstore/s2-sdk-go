//go:build specvectors

package s2

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

type dateVector struct {
	vectorCase
	Field        string          `json:"field"`
	EpochSecs    vectorNumber    `json:"epoch_secs"`
	SubsecMillis int64           `json:"subsec_millis"`
	Expect       json.RawMessage `json:"expect"`
}

// spec: r1 D4
func TestSpecVectorsDates(t *testing.T) {
	runVectors(t, "dates.json", func(t *testing.T, c dateVector) {
		secs := c.EpochSecs.intValue(t, "epoch_secs", 64, true)
		date := time.Unix(secs, c.SubsecMillis*int64(time.Millisecond)).UTC()

		switch c.Field {
		case "access_token.expires_at":
			var want string
			if err := json.Unmarshal(c.Expect, &want); err != nil {
				t.Fatalf("unexpected expect: %s", c.Expect)
			}
			client, rec := newRecordingClient(t)
			_, err := client.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{ID: "token", ExpiresAt: &date})
			expectOutcome(t, "AccessTokens.Issue", sendOutcome(err, rec), want)

		case "metrics.timestamp":
			t.Errorf("metrics Start and End take int64 seconds; D4 requires time.Time")

		default:
			t.Fatalf("unknown field %s", c.Field)
		}
	})
}
