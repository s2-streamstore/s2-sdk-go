//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
)

type batcherVector struct {
	vectorCase
	Options struct {
		MaxBatchRecords *int          `json:"max_batch_records"`
		MaxBatchBytes   *uint64       `json:"max_batch_bytes"`
		FencingToken    *string       `json:"fencing_token"`
		MatchSeqNum     *vectorNumber `json:"match_seq_num"`
	} `json:"options"`
	Records []struct {
		BodyLen   int           `json:"body_len"`
		Timestamp *vectorNumber `json:"timestamp"`
	} `json:"records"`
	InputEnd json.RawMessage `json:"input_end"`
	Expect   json.RawMessage `json:"expect"`
}

type batcherExpect struct {
	Batches []struct {
		Records      []int         `json:"records"`
		MatchSeqNum  *vectorNumber `json:"match_seq_num"`
		FencingToken *string       `json:"fencing_token"`
	} `json:"batches"`
	End string `json:"end"`
}

// spec: r1 A2, A5, A5b, D5
func TestSpecVectorsBatcher(t *testing.T) {
	runVectors(t, "batcher.json", func(t *testing.T, c batcherVector) {
		if string(c.InputEnd) != `"clean"` {
			t.Skip("the batcher takes records that are already built, so its input can't fail upstream")
		}
		want := c.expect(t)

		// A long linger, so a batch completes only by size or input end.
		opts := &BatchingOptions{Linger: time.Minute, FencingToken: c.Options.FencingToken}
		if c.Options.MaxBatchRecords != nil {
			opts.MaxRecords = *c.Options.MaxBatchRecords
		}
		if c.Options.MaxBatchBytes != nil {
			opts.MaxMeteredBytes = *c.Options.MaxBatchBytes
		}
		opts.MatchSeqNum = c.Options.MatchSeqNum.optionalUint64(t)
		// Distinct body bytes let the checks below tell records apart
		// without changing their metered size.
		records := make([]AppendRecord, len(c.Records))
		for i, r := range c.Records {
			body := bytes.Repeat([]byte{byte(i + 1)}, r.BodyLen)
			records[i] = AppendRecord{Body: body, Timestamp: r.Timestamp.optionalUint64(t)}
		}

		var batcher *Batcher
		if err := catchPanic(func() { batcher = NewBatcher(context.Background(), opts) }); err != nil {
			t.Fatalf("NewBatcher: %v", err)
		}

		end := outcomeClean
		for _, record := range records {
			if err := batcher.Add(record, nil); err != nil {
				end = openOutcome(err)
				break
			}
		}
		// After an error, the batcher itself must drop the partial batch
		// (A5b), so Close must not emit it.
		batcher.Close()
		var got []*AppendInput
		for batch := range batcher.Batches() {
			got = append(got, batch.Input)
		}

		if end != want.End {
			t.Errorf("end: got %s, want %s", end, want.End)
		}
		if len(got) != len(want.Batches) {
			t.Fatalf("got %d batches, want %d", len(got), len(want.Batches))
		}
		for i, batch := range got {
			wantBatch := want.Batches[i]
			if len(batch.Records) != len(wantBatch.Records) {
				t.Errorf("batch %d: got %d records, want records %v", i, len(batch.Records), wantBatch.Records)
				continue
			}
			for j, index := range wantBatch.Records {
				gotRecord, wantRecord := batch.Records[j], records[index]
				if !bytes.Equal(gotRecord.Body, wantRecord.Body) || fmtUint64(gotRecord.Timestamp) != fmtUint64(wantRecord.Timestamp) || len(gotRecord.Headers) != 0 {
					t.Errorf("batch %d record %d: does not match input record %d", i, j, index)
				}
			}
			if got, want := fmtUint64(batch.MatchSeqNum), fmtUint64(wantBatch.MatchSeqNum.optionalUint64(t)); got != want {
				t.Errorf("batch %d: got match_seq_num %s, want %s", i, got, want)
			}
			if got, want := fmtToken(batch.FencingToken), fmtToken(wantBatch.FencingToken); got != want {
				t.Errorf("batch %d: got fencing_token %s, want %s", i, got, want)
			}
		}
	})
}

// expect takes the if_representable branch, since a uint64 represents every
// value in these cases.
func (c batcherVector) expect(t *testing.T) batcherExpect {
	t.Helper()
	raw := c.Expect
	var branches struct {
		IfRepresentable json.RawMessage `json:"if_representable"`
	}
	if json.Unmarshal(raw, &branches) == nil && branches.IfRepresentable != nil {
		raw = branches.IfRepresentable
	}
	var want batcherExpect
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("unexpected expect: %s", c.Expect)
	}
	return want
}

func fmtToken(token *string) string {
	if token == nil {
		return unsetLabel
	}
	return `"` + *token + `"`
}
