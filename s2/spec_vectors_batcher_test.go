//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"slices"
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

// spec: r1 A2, A5, A5b, A5c, D5
func TestSpecVectorsBatcher(t *testing.T) {
	// A long linger, so a batch completes only by size or input end.
	linger := time.Minute
	batchers := []struct {
		name  string
		batch func([]AppendRecord, *BatchingOptions) (iter.Seq2[*AppendInput, error], error)
	}{
		{"Batch", func(records []AppendRecord, opts *BatchingOptions) (iter.Seq2[*AppendInput, error], error) {
			ch := make(chan AppendRecord, len(records))
			for _, record := range records {
				ch <- record
			}
			close(ch)
			return Batch(context.Background(), ch, opts)
		}},
		{"BatchIter", func(records []AppendRecord, opts *BatchingOptions) (iter.Seq2[*AppendInput, error], error) {
			return BatchIter(slices.Values(records), opts)
		}},
	}
	runVectors(t, "batcher.json", func(t *testing.T, c batcherVector) {
		if string(c.InputEnd) != `"clean"` {
			t.Skip("Go batching takes records that are already built, so its input can't fail upstream")
		}
		want := c.expect(t)

		opts := &BatchingOptions{Linger: &linger, FencingToken: c.Options.FencingToken}
		if c.Options.MaxBatchRecords != nil {
			opts.MaxBatchRecords = *c.Options.MaxBatchRecords
		}
		if c.Options.MaxBatchBytes != nil {
			opts.MaxBatchBytes = *c.Options.MaxBatchBytes
		}
		opts.MatchSeqNum = c.Options.MatchSeqNum.optionalUint64(t)
		// Distinct body bytes let the checks below tell records apart
		// without changing their metered size.
		records := make([]AppendRecord, len(c.Records))
		for i, r := range c.Records {
			body := bytes.Repeat([]byte{byte(i + 1)}, r.BodyLen)
			records[i] = AppendRecord{Body: body, Timestamp: r.Timestamp.optionalUint64(t)}
		}

		for _, batcher := range batchers {
			t.Run(batcher.name, func(t *testing.T) {
				batches, err := batcher.batch(records, opts)
				if err != nil {
					t.Fatalf("%s: %v", batcher.name, err)
				}
				end := outcomeClean
				var got []*AppendInput
				for batch, err := range batches {
					if err != nil {
						end = openOutcome(err)
						break
					}
					got = append(got, batch)
				}
				checkBatches(t, records, got, end, want)
			})
		}
	})
}

func checkBatches(t *testing.T, records []AppendRecord, got []*AppendInput, end string, want batcherExpect) {
	t.Helper()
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
}

// expectBatchingOpens opens every API that batches records with opts, and
// checks each outcome against want.
func expectBatchingOpens(t *testing.T, opts BatchingOptions, want string) {
	t.Helper()
	ctx := context.Background()
	_, err := Batch(ctx, nil, &opts)
	expectOutcome(t, "Batch", openOutcome(err), want)
	_, err = BatchIter(nil, &opts)
	expectOutcome(t, "BatchIter", openOutcome(err), want)
	_, err = NewBatchAccumulator(&opts)
	expectOutcome(t, "NewBatchAccumulator", openOutcome(err), want)

	client, _ := newRecordingClient(t)
	producer, err := client.Basin("my-basin").Stream("s").Producer(ctx, &ProducerOptions{
		Linger:          opts.Linger,
		MaxBatchRecords: opts.MaxBatchRecords,
		MaxBatchBytes:   opts.MaxBatchBytes,
		FencingToken:    opts.FencingToken,
		MatchSeqNum:     opts.MatchSeqNum,
	})
	if producer != nil {
		_ = producer.Close()
	}
	expectOutcome(t, "Producer", openOutcome(err), want)
}

// expectLingerOpens checks a linger on Batch and Producer, the batchers that
// linger. Synchronous batching has no linger (spec A5c).
func expectLingerOpens(t *testing.T, linger time.Duration, want string) {
	t.Helper()
	ctx := context.Background()
	_, err := Batch(ctx, nil, &BatchingOptions{Linger: &linger})
	expectOutcome(t, "Batch", openOutcome(err), want)
	client, _ := newRecordingClient(t)
	producer, err := client.Basin("my-basin").Stream("s").Producer(ctx, &ProducerOptions{Linger: &linger})
	if producer != nil {
		_ = producer.Close()
	}
	expectOutcome(t, "Producer", openOutcome(err), want)
}

// expect takes the if_representable branch, since a uint64 represents every
// value in these cases.
func (c batcherVector) expect(t *testing.T) batcherExpect {
	t.Helper()
	raw := representable(c.Expect)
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
