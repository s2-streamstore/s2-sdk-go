package s2

import (
	"context"
	"fmt"
	"iter"
	"math"
	"time"
)

const defaultLinger = 5 * time.Millisecond

// batchingConfig is validated batching options, shared by [Producer],
// [Batch], [BatchIter], and [BatchAccumulator].
type batchingConfig struct {
	linger          time.Duration
	maxBatchRecords int
	maxBatchBytes   uint64
	fencingToken    *string
}

func newBatchingConfig(linger *time.Duration, maxBatchRecords *int, maxBatchBytes *uint64, fencingToken *string) (batchingConfig, error) {
	config := batchingConfig{
		linger:          defaultLinger,
		maxBatchRecords: MaxBatchRecords,
		maxBatchBytes:   MaxBatchMeteredBytes,
		fencingToken:    cloneStringPtr(fencingToken),
	}
	if linger != nil {
		if *linger < 0 {
			return config, newValidationError("Linger must not be negative")
		}
		config.linger = *linger
	}
	if maxBatchRecords != nil {
		if *maxBatchRecords < 1 || *maxBatchRecords > MaxBatchRecords {
			return config, newValidationError(fmt.Sprintf("MaxBatchRecords must be 1 to %d, got %d", MaxBatchRecords, *maxBatchRecords))
		}
		config.maxBatchRecords = *maxBatchRecords
	}
	if maxBatchBytes != nil {
		if *maxBatchBytes < MinRecordMeteredBytes || *maxBatchBytes > MaxBatchMeteredBytes {
			return config, newValidationError(fmt.Sprintf("MaxBatchBytes must be %d to %d, got %d", MinRecordMeteredBytes, MaxBatchMeteredBytes, *maxBatchBytes))
		}
		config.maxBatchBytes = *maxBatchBytes
	}
	if fencingToken != nil && len(*fencingToken) > MaxFencingTokenLength {
		return config, newValidationError(fmt.Sprintf("fencing token exceeds %d bytes in length", MaxFencingTokenLength))
	}
	return config, nil
}

// validateRecord validates a record to be batched and returns its metered
// size.
func (c batchingConfig) validateRecord(record AppendRecord) (int64, error) {
	size, err := validateAppendInput(&AppendInput{Records: []AppendRecord{record}})
	if err != nil {
		return 0, err
	}
	if uint64(size) > c.maxBatchBytes {
		return 0, newValidationError(fmt.Sprintf("record size %d bytes exceeds MaxBatchBytes %d", size, c.maxBatchBytes))
	}
	return size, nil
}

func newBatchingOpConfig(opts *BatchingOptions) (batchingConfig, error) {
	if opts == nil {
		opts = &BatchingOptions{}
	}
	return newBatchingConfig(opts.Linger, opts.MaxBatchRecords, opts.MaxBatchBytes, opts.FencingToken)
}

// newSyncBatchingConfig is newBatchingOpConfig for synchronous batching,
// which has no linger, so Linger is neither used nor checked (spec A5c).
func newSyncBatchingConfig(opts *BatchingOptions) (batchingConfig, error) {
	if opts == nil {
		opts = &BatchingOptions{}
	}
	return newBatchingConfig(nil, opts.MaxBatchRecords, opts.MaxBatchBytes, opts.FencingToken)
}

func batchingOp(operation string) opScope {
	// Batching sends nothing, so none of its errors have side effects.
	return opScope{operation: operation, readOnly: true}
}

// BatchAccumulator builds batches one record at a time. It is not safe for
// concurrent use.
type BatchAccumulator struct {
	op     opScope
	config batchingConfig
	// nextMatchSeqNum is the match_seq_num of the buffered batch, or of the
	// next batch if none is buffered. It is nil if MatchSeqNum is not set.
	nextMatchSeqNum *uint64
	records         []AppendRecord
	bytes           uint64
}

// NewBatchAccumulator returns an empty [BatchAccumulator]. It ignores
// opts.Linger.
func NewBatchAccumulator(opts *BatchingOptions) (*BatchAccumulator, error) {
	op := batchingOp("batch_accumulator")
	config, err := newSyncBatchingConfig(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return newBatchAccumulator(op, config, matchSeqNumOf(opts)), nil
}

func newBatchAccumulator(op opScope, config batchingConfig, matchSeqNum *uint64) *BatchAccumulator {
	return &BatchAccumulator{op: op, config: config, nextMatchSeqNum: cloneUint64Ptr(matchSeqNum)}
}

// matchSeqNumOf returns a copy of opts.MatchSeqNum.
func matchSeqNumOf(opts *BatchingOptions) *uint64 {
	if opts == nil {
		return nil
	}
	return cloneUint64Ptr(opts.MatchSeqNum)
}

// Push adds a copy of record to the buffered batch and reports true. It
// reports false, and adds nothing, if the buffered batch is not empty and
// record does not fit: call [BatchAccumulator.Take] and push record again.
// An invalid record, or one that would make the batch's match_seq_num range
// exceed the largest uint64, fails with a [ValidationError] and adds nothing.
func (a *BatchAccumulator) Push(record AppendRecord) (bool, error) {
	pushed, err := a.push(record)
	return pushed, a.op.fail(err, 0)
}

func (a *BatchAccumulator) push(record AppendRecord) (bool, error) {
	metered, err := a.config.validateRecord(record)
	if err != nil {
		return false, err
	}
	size := uint64(metered)
	if len(a.records) > 0 && (len(a.records) == a.config.maxBatchRecords || a.bytes+size > a.config.maxBatchBytes) {
		return false, nil
	}
	if a.nextMatchSeqNum != nil && uint64(len(a.records))+1 > math.MaxUint64-*a.nextMatchSeqNum {
		return false, newValidationError("match_seq_num would exceed the largest uint64")
	}
	a.records = append(a.records, cloneAppendRecord(record))
	a.bytes += size
	return true, nil
}

// Take returns the buffered batch and empties the accumulator, or returns nil
// if no record is buffered. The batch carries the fencing token and
// match_seq_num, if set, and the next batch's match_seq_num follows it.
func (a *BatchAccumulator) Take() *AppendInput {
	if len(a.records) == 0 {
		return nil
	}
	input := &AppendInput{
		Records:      a.records,
		MatchSeqNum:  cloneUint64Ptr(a.nextMatchSeqNum),
		FencingToken: cloneStringPtr(a.config.fencingToken),
	}
	if a.nextMatchSeqNum != nil {
		next := *a.nextMatchSeqNum + uint64(len(a.records))
		a.nextMatchSeqNum = &next
	}
	a.records = nil
	a.bytes = 0
	return input
}

// Len returns the number of buffered records.
func (a *BatchAccumulator) Len() int {
	return len(a.records)
}

// MeteredBytes returns the metered size of the buffered records.
func (a *BatchAccumulator) MeteredBytes() uint64 {
	return a.bytes
}

// IsFull reports whether no further record could fit in the buffered batch.
func (a *BatchAccumulator) IsFull() bool {
	return len(a.records) == a.config.maxBatchRecords || a.config.maxBatchBytes-a.bytes < MinRecordMeteredBytes
}

// Clear drops the buffered records. The next batch keeps the match_seq_num
// the dropped batch would have had.
func (a *BatchAccumulator) Clear() {
	a.records = nil
	a.bytes = 0
}

// BatchIter groups records into batches as it is ranged over. A batch is
// yielded once it is full, or before a record that does not fit in it, and
// the last batch at the end of records. An invalid record ends iteration with
// a [ValidationError] and drops the batch it would have joined. BatchIter
// fails at once if opts is invalid. It ignores opts.Linger. Each range over
// the result starts again from the first record and the opts.MatchSeqNum
// passed to BatchIter.
func BatchIter(records iter.Seq[AppendRecord], opts *BatchingOptions) (iter.Seq2[*AppendInput, error], error) {
	op := batchingOp("batch_iter")
	config, err := newSyncBatchingConfig(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	matchSeqNum := matchSeqNumOf(opts)
	return func(yield func(*AppendInput, error) bool) {
		acc := newBatchAccumulator(op, config, matchSeqNum)
		for record := range records {
			pushed, err := acc.push(record)
			if err == nil && !pushed {
				// Snapshot the overflowing record before yielding control back
				// to the caller, so caller mutations have no effect (spec C10).
				record = cloneAppendRecord(record)
				if !yield(acc.Take(), nil) {
					return
				}
				_, err = acc.push(record)
			}
			if err != nil {
				yield(nil, op.fail(err, 0))
				return
			}
			if acc.IsFull() && !yield(acc.Take(), nil) {
				return
			}
		}
		if acc.Len() > 0 {
			yield(acc.Take(), nil)
		}
	}, nil
}

// Batch groups records from a channel into batches as it is ranged over. A
// batch is yielded once it is full, before a record that does not fit in it,
// once opts.Linger has passed since its first record arrived, and at the end
// of records. Close records to end the input.
//
// Batch reads no records while the caller handles a batch. Breaking out of
// the range drops the records Batch has read but not yielded, and leaves the
// rest in the channel. An invalid record ends
// iteration with a [ValidationError], and canceling ctx ends it with an
// [AbortedError]; either way, the batch being built is dropped. Batch fails
// at once if opts is invalid. The result can be ranged over once.
func Batch(ctx context.Context, records <-chan AppendRecord, opts *BatchingOptions) (iter.Seq2[*AppendInput, error], error) {
	op := batchingOp("batch")
	config, err := newBatchingOpConfig(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	acc := newBatchAccumulator(op, config, matchSeqNumOf(opts))
	ranged := false
	return func(yield func(*AppendInput, error) bool) {
		if ranged {
			return
		}
		ranged = true

		var timer *time.Timer
		var lingerDone <-chan time.Time
		defer func() {
			// The iterator cannot run again, so release what it holds.
			acc.Clear()
			if timer != nil {
				timer.Stop()
			}
		}()
		emit := func() bool {
			if timer != nil {
				timer.Stop()
				timer, lingerDone = nil, nil
			}
			return yield(acc.Take(), nil)
		}
		// Iteration ends after a failure, which drops the batch being built.
		fail := func(err error) {
			yield(nil, op.fail(err, 0))
		}
		// add adds record to the batch, first yielding the batch if record
		// does not fit, and reports whether to go on.
		add := func(record AppendRecord) bool {
			pushed, err := acc.push(record)
			if err == nil && !pushed {
				// Snapshot the overflowing record before yielding control back
				// to the caller, so caller mutations have no effect (spec C10).
				record = cloneAppendRecord(record)
				if !emit() {
					return false
				}
				// ctx may have been canceled while the caller handled the batch.
				if err := ctx.Err(); err != nil {
					fail(newAbortedError(err))
					return false
				}
				_, err = acc.push(record)
			}
			if err != nil {
				fail(err)
				return false
			}
			if acc.IsFull() {
				return emit()
			}
			if acc.Len() == 1 && config.linger > 0 {
				timer = time.NewTimer(config.linger)
				lingerDone = timer.C
			}
			return true
		}

		for {
			if err := ctx.Err(); err != nil {
				fail(newAbortedError(err))
				return
			}
			// A batch whose linger has passed goes before any more records.
			select {
			case <-lingerDone:
				if !emit() {
					return
				}
				continue
			default:
			}
			var record AppendRecord
			var ok bool
			if acc.Len() > 0 && config.linger == 0 {
				// With no linger, a batch takes every record that is
				// already waiting, then goes.
				select {
				case record, ok = <-records:
				case <-ctx.Done():
					continue
				default:
					if !emit() {
						return
					}
					continue
				}
			} else {
				select {
				case record, ok = <-records:
				case <-lingerDone:
					if !emit() {
						return
					}
					continue
				case <-ctx.Done():
					continue
				}
			}
			if !ok {
				if acc.Len() > 0 {
					emit()
				}
				return
			}
			if !add(record) {
				return
			}
		}
	}, nil
}
