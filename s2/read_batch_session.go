package s2

import (
	"context"
	"iter"
)

// ReadBatchSession reads records from a stream like [ReadSession], but returns
// them in batches as the server sent them instead of one at a time. Batch
// boundaries don't mean anything about the data: they don't match the
// batches that were appended, and the server can group the same records
// differently on another read. Use a ReadBatchSession to handle records in
// groups or to see how the server sends them. It never returns an empty
// batch.
//
// A ReadBatchSession reads from the network only inside
// [ReadBatchSession.Next] and [ReadBatchSession.UntilCaughtUp]. Call those
// from one goroutine at a time. [ReadBatchSession.Close] and canceling the
// opening context work from any goroutine.
type ReadBatchSession struct {
	reader      *streamReader
	current     *ReadBatch
	err         error
	errObserved bool
}

// Opens a streaming read session that returns records in batches. It sends no
// request until you call Next or iterate UntilCaughtUp.
// Call Close when done consuming batches. Canceling ctx aborts the session,
// so pass a context that lasts as long as the session. A Count or Bytes of 0
// fails with a [ValidationError].
func (s *StreamClient) ReadBatchSession(ctx context.Context, opts *ReadOptions) (*ReadBatchSession, error) {
	reader, err := s.openStreamReader(ctx, opts, "read_batch_session")
	if err != nil {
		return nil, err
	}
	return &ReadBatchSession{reader: reader}, nil
}

// advance moves iteration to the next batch. A batch is delivered whole: the
// session's state becomes what a ReadSession has after returning the batch's
// last record (spec R6a, R7).
func (s *ReadBatchSession) advance(stopWhenCaughtUp bool) advanceResult {
	r := s.reader
	if ended, endErr := r.settled(); ended {
		s.err = endErr
		return advancedEnd
	}
	batch, outcome := r.fetch(stopWhenCaughtUp)
	switch outcome {
	case fetchEnded:
		_, s.err = r.outcome()
		return advancedEnd
	case fetchedCaughtUp:
		return advancedCaughtUp
	}
	// A count or bytes stop settles atomically with the batch (spec R9, R10c).
	closeOnFinal := r.attempt == nil && r.limitsReached()
	if !r.deliver(batch, len(batch.records)-1, closeOnFinal) {
		_, s.err = r.outcome()
		return advancedEnd
	}
	s.current = &ReadBatch{Records: batch.records, Tail: batch.tail}
	return advancedItem
}

// Blocks until a batch is available or the session ends. When it returns
// true, Batch() yields the batch. When it returns false, call Err().
func (s *ReadBatchSession) Next() bool {
	if s == nil || s.reader == nil {
		return false
	}
	for {
		switch s.advance(false) {
		case advancedItem:
			return true
		case advancedEnd:
			s.errObserved = true
			return false
		}
	}
}

// UntilCaughtUp iterates the session's batches until it is caught up with the
// stream's tail. It ends with no batches if the session is already caught up.
// Ending, or breaking out of the loop, leaves the session open, so later calls
// to Next continue from the next batch. If the session ends with an error,
// the loop yields it and stops, and Err returns it too. A loop started after
// the session ended yields nothing, unless Close ended the session before it
// caught up: then each such loop yields a [SessionClosedError]. If a stop
// condition ends the session first, the loop stops with no error and
// IsCaughtUp stays false.
func (s *ReadBatchSession) UntilCaughtUp() iter.Seq2[*ReadBatch, error] {
	return func(yield func(*ReadBatch, error) bool) {
		if s == nil || s.reader == nil {
			return
		}
		for !s.IsCaughtUp() {
			switch s.advance(true) {
			case advancedCaughtUp:
				return
			case advancedEnd:
				shouldYield := untilCaughtUpYieldsEnd(s.err, s.errObserved)
				s.errObserved = true
				if shouldYield {
					yield(nil, s.err)
				}
				return
			}
			if !yield(s.current, nil) {
				return
			}
		}
	}
}

// Returns the batch that Next last returned.
func (s *ReadBatchSession) Batch() *ReadBatch {
	return s.current
}

// Reports the error, if any, that ended the session.
func (s *ReadBatchSession) Err() error {
	return s.err
}

// Stops the session. Unless it already ended on a stop condition or error,
// Next then returns false and Err returns a *SessionClosedError. Safe to call
// from any goroutine. Close always returns nil.
func (s *ReadBatchSession) Close() error {
	if s == nil || s.reader == nil {
		return nil
	}
	s.reader.closeByCaller()
	return nil
}

// IsOpen reports whether the session can still return batches. It is false
// once the session ends on a stop condition or error, and as soon as Close is
// called, the opening context is canceled, or the client is closed, even while
// Next is waiting.
func (s *ReadBatchSession) IsOpen() bool {
	if s == nil || s.reader == nil {
		return false
	}
	return s.reader.isOpen()
}

// IsCaughtUp reports whether the latest message the session received showed
// it had read up to the stream's tail. Use [StreamClient.CheckTail] for the
// current tail.
func (s *ReadBatchSession) IsCaughtUp() bool {
	if s == nil || s.reader == nil {
		return false
	}
	return s.reader.IsCaughtUp()
}

// NextSeqNum returns the sequence number of the next record the session
// will return, and whether that number is known. Resuming from it reads
// every record that Next and UntilCaughtUp have not yet returned. If the
// session started at a
// sequence number without Clamp, the number is known before any batch
// arrives; otherwise the number is known once the server reports a position.
func (s *ReadBatchSession) NextSeqNum() (uint64, bool) {
	if s == nil || s.reader == nil {
		return 0, false
	}
	return s.reader.nextSeqNum()
}

// Returns the last observed tail position, if known.
func (s *ReadBatchSession) LastObservedTail() *StreamPosition {
	if s == nil || s.reader == nil {
		return nil
	}
	return s.reader.lastObservedTail()
}
