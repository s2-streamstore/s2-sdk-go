package s2

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// nextBatch ranges over batches in the background and returns its first
// result, failing the test if none arrives in time.
func nextBatch(t *testing.T, batches func(func(*AppendInput, error) bool)) (*AppendInput, error) {
	t.Helper()
	type result struct {
		batch *AppendInput
		err   error
	}
	got := make(chan result, 1)
	go func() {
		for batch, err := range batches {
			got <- result{batch, err}
			return
		}
		close(got)
	}()
	select {
	case r, ok := <-got:
		if !ok {
			t.Fatal("iteration ended without a batch")
		}
		return r.batch, r.err
	case <-time.After(5 * time.Second):
		t.Fatal("no batch arrived")
		return nil, nil
	}
}

// spec: r1 A5
func TestBatchLinger(t *testing.T) {
	linger := 50 * time.Millisecond
	records := make(chan AppendRecord, 1)
	records <- AppendRecord{Body: []byte("a")}
	batches, err := Batch(context.Background(), records, &BatchingOptions{Linger: &linger})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	batch, err := nextBatch(t, batches)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < linger {
		t.Fatalf("batch came after %v, before the %v linger", elapsed, linger)
	}
	if len(batch.Records) != 1 {
		t.Fatalf("got %d records, want 1", len(batch.Records))
	}
}

func TestBatchZeroLingerTakesWaitingRecords(t *testing.T) {
	linger := time.Duration(0)
	records := make(chan AppendRecord, 3)
	for range 3 {
		records <- AppendRecord{Body: []byte("a")}
	}
	batches, err := Batch(context.Background(), records, &BatchingOptions{Linger: &linger})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := nextBatch(t, batches)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Records) != 3 {
		t.Fatalf("got %d records, want the 3 that were waiting", len(batch.Records))
	}
}

// spec: r1 T8
func TestBatchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	records := make(chan AppendRecord)
	linger := time.Hour
	batches, err := Batch(ctx, records, &BatchingOptions{Linger: &linger})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		// The send completes once Batch has read the record into a batch.
		records <- AppendRecord{Body: []byte("a")}
		cancel()
	}()
	batch, err := nextBatch(t, batches)
	if batch != nil {
		t.Fatal("got a batch after cancel, want the partial batch dropped")
	}
	var aborted *AbortedError
	if !errors.As(err, &aborted) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want an AbortedError wrapping context.Canceled", err)
	}
	if !strings.HasPrefix(err.Error(), "batch: ") {
		t.Fatalf("got %q, want it to name the batch operation", err)
	}
}

// spec: r1 T8
func TestBatchCanceledWhileHandlingBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The second record does not fit with the first, and fills a batch alone.
	records := make(chan AppendRecord, 2)
	records <- AppendRecord{Body: []byte("a")}
	records <- AppendRecord{Body: make([]byte, 17)}
	linger := time.Hour
	batches, err := Batch(ctx, records, &BatchingOptions{Linger: &linger, MaxBatchBytes: 25})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]error, 0, 2)
	for batch, err := range batches {
		if batch != nil {
			cancel()
		}
		got = append(got, err)
	}
	var aborted *AbortedError
	if len(got) != 2 || !errors.As(got[1], &aborted) {
		t.Fatalf("got %v, want one batch then an AbortedError", got)
	}
}

// spec: r1 E7
func TestBatchingErrorsNameTheOperation(t *testing.T) {
	invalid := &BatchingOptions{MaxBatchBytes: 7}
	_, batchErr := Batch(context.Background(), nil, invalid)
	_, iterErr := BatchIter(nil, invalid)
	_, accErr := NewBatchAccumulator(invalid)
	acc, err := NewBatchAccumulator(&BatchingOptions{MaxBatchBytes: 8})
	if err != nil {
		t.Fatal(err)
	}
	_, pushErr := acc.Push(AppendRecord{Body: []byte("a")})
	batches, err := BatchIter(slices.Values([]AppendRecord{{Body: make([]byte, MaxBatchMeteredBytes)}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	var recordErr error
	for _, err := range batches {
		recordErr = err
	}

	for _, tc := range []struct {
		err    error
		prefix string
	}{
		{batchErr, "batch: "},
		{iterErr, "batch_iter: "},
		{accErr, "batch_accumulator: "},
		{pushErr, "batch_accumulator: "},
		{recordErr, "batch_iter: "},
	} {
		var validation *ValidationError
		if !errors.As(tc.err, &validation) || !strings.HasPrefix(tc.err.Error(), tc.prefix) {
			t.Errorf("got %v, want a ValidationError starting %q", tc.err, tc.prefix)
		}
	}
}

// spec: r1 A5c
func TestBatchAccumulator(t *testing.T) {
	// Two 9-byte records leave 7 bytes, too few for any record.
	acc, err := NewBatchAccumulator(&BatchingOptions{MaxBatchBytes: 25, MatchSeqNum: Ptr(uint64(5))})
	if err != nil {
		t.Fatal(err)
	}
	push := func(body string) bool {
		t.Helper()
		pushed, err := acc.Push(AppendRecord{Body: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		return pushed
	}

	body := []byte("a")
	if _, err := acc.Push(AppendRecord{Body: body}); err != nil {
		t.Fatal(err)
	}
	body[0] = 'x'
	push("b")
	if !acc.IsFull() || acc.Len() != 2 || acc.MeteredBytes() != 18 {
		t.Fatalf("got full=%v len=%d bytes=%d, want a full batch of 2 records and 18 bytes", acc.IsFull(), acc.Len(), acc.MeteredBytes())
	}
	if push("c") {
		t.Fatal("pushed a record into a full batch")
	}

	batch := acc.Take()
	if len(batch.Records) != 2 || string(batch.Records[0].Body) != "a" || *batch.MatchSeqNum != 5 {
		t.Fatalf("got %+v, want records a and b at match_seq_num 5", batch)
	}
	if acc.Take() != nil {
		t.Fatal("Take on an empty accumulator returned a batch")
	}

	push("c")
	acc.Clear()
	push("d")
	if got := *acc.Take().MatchSeqNum; got != 7 {
		t.Fatalf("got match_seq_num %d after Clear, want 7", got)
	}
}

// spec: r1 C10
func TestBatchIterKeepsMatchSeqNumFromWhenCalled(t *testing.T) {
	opts := &BatchingOptions{MatchSeqNum: Ptr(uint64(5))}
	batches, err := BatchIter(slices.Values([]AppendRecord{{Body: []byte("x")}}), opts)
	if err != nil {
		t.Fatal(err)
	}
	*opts.MatchSeqNum = 99
	for range 2 {
		for batch, err := range batches {
			if err != nil {
				t.Fatal(err)
			}
			if batch.MatchSeqNum == nil {
				t.Fatal("got no match_seq_num, want 5")
			}
			if *batch.MatchSeqNum != 5 {
				t.Fatalf("got match_seq_num %d, want 5", *batch.MatchSeqNum)
			}
		}
		opts.MatchSeqNum = nil
	}
}

// spec: r1 D3
func TestMinRecordMeteredBytesIsTheSmallestRecord(t *testing.T) {
	if got := (AppendRecord{}).MeteredBytes(); got != MinRecordMeteredBytes {
		t.Fatalf("empty record is %d metered bytes, want %d", got, MinRecordMeteredBytes)
	}
}

// spec: r1 A5c
func TestSyncBatchingIgnoresLinger(t *testing.T) {
	opts := &BatchingOptions{Linger: Ptr(-time.Millisecond)}
	if _, err := NewBatchAccumulator(opts); err != nil {
		t.Errorf("NewBatchAccumulator: %v", err)
	}
	if _, err := BatchIter(slices.Values([]AppendRecord{{Body: []byte("a")}}), opts); err != nil {
		t.Errorf("BatchIter: %v", err)
	}
	if _, err := Batch(context.Background(), nil, opts); err == nil {
		t.Error("Batch accepted a negative Linger")
	}
}

// Mutating an overflowing record's backing slice while handling the yielded
// preceding batch must not alter the next batch.
//
// spec: r1 C10, A5b, A5c
func TestBatchAndBatchIterSnapshotOverflowingRecord(t *testing.T) {
	opts := &BatchingOptions{MaxBatchBytes: 24} // fits one 16-byte record (8+8)

	t.Run("BatchIter", func(t *testing.T) {
		secondBody := []byte("original")
		records := func(yield func(AppendRecord) bool) {
			if !yield(AppendRecord{Body: []byte("12345678")}) {
				return
			}
			yield(AppendRecord{Body: secondBody})
		}
		batches, err := BatchIter(records, opts)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for batch, err := range batches {
			if err != nil {
				t.Fatal(err)
			}
			if len(batch.Records) != 1 {
				t.Fatalf("batch record count = %d, want 1", len(batch.Records))
			}
			got = append(got, string(batch.Records[0].Body))
			if len(got) == 1 {
				copy(secondBody, "MUTATED!")
			}
		}
		if len(got) != 2 || got[0] != "12345678" || got[1] != "original" {
			t.Fatalf("batches = %q, want [\"12345678\" \"original\"]", got)
		}
	})

	t.Run("Batch", func(t *testing.T) {
		secondBody := []byte("original")
		ch := make(chan AppendRecord, 2)
		ch <- AppendRecord{Body: []byte("12345678")}
		ch <- AppendRecord{Body: secondBody}
		close(ch)
		batches, err := Batch(context.Background(), ch, opts)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for batch, err := range batches {
			if err != nil {
				t.Fatal(err)
			}
			if len(batch.Records) != 1 {
				t.Fatalf("batch record count = %d, want 1", len(batch.Records))
			}
			got = append(got, string(batch.Records[0].Body))
			if len(got) == 1 {
				copy(secondBody, "MUTATED!")
			}
		}
		if len(got) != 2 || got[0] != "12345678" || got[1] != "original" {
			t.Fatalf("batches = %q, want [\"12345678\" \"original\"]", got)
		}
	})
}
