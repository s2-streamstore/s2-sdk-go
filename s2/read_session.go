package s2

import (
	"context"
	"sync"
	"sync/atomic"
)

type caughtUpResult struct {
	done chan struct{}
	tail StreamPosition
	err  error
}

// caughtUpState stores the current tail state and pending futures.
type caughtUpState struct {
	mu          sync.Mutex
	tail        *StreamPosition
	terminalErr error
	pending     []*caughtUpResult
}

func (c *caughtUpState) isCaughtUp() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tail != nil
}

func (c *caughtUpState) setCaughtUp(tail StreamPosition) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terminalErr != nil {
		return
	}
	c.tail = &tail
	for _, result := range c.pending {
		result.tail = tail
		close(result.done)
	}
	c.pending = nil
}

func (c *caughtUpState) setBehind() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terminalErr != nil {
		return
	}
	c.tail = nil
}

// end settles pending futures. A clean end keeps an observed tail.
func (c *caughtUpState) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terminalErr != nil {
		return
	}
	if err == nil {
		err = newSessionClosedError(nil)
	} else {
		c.tail = nil
	}
	c.terminalErr = err
	for _, result := range c.pending {
		result.err = err
		close(result.done)
	}
	c.pending = nil
}

// finish ends the caught-up state once iteration ends (spec R7c): the session
// is no longer caught up, and later futures fail with the session's failure
// or a *SessionClosedError.
func (c *caughtUpState) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tail = nil
	if c.terminalErr == nil {
		c.terminalErr = newSessionClosedError(nil)
	}
	for _, result := range c.pending {
		result.err = c.terminalErr
		close(result.done)
	}
	c.pending = nil
}

func (c *caughtUpState) newFuture() *CaughtUpFuture {
	result := &caughtUpResult{done: make(chan struct{})}
	future := &CaughtUpFuture{result: result}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tail != nil {
		result.tail = *c.tail
		close(result.done)
		return future
	}
	if c.terminalErr != nil {
		result.err = c.terminalErr
		close(result.done)
		return future
	}
	c.pending = append(c.pending, result)
	return future
}

type ReadSession struct {
	reader              *streamReader
	pending             []SequencedRecord
	pendingCaughtUpTail *StreamPosition
	pendingConsumed     chan struct{}
	pendingNext         *StreamPosition
	current             SequencedRecord
	// position advances as records are returned by Next, so buffered records
	// that were never returned are read again on resume.
	position atomic.Pointer[StreamPosition]
	err      error
	closed   atomic.Bool
	// finished is set once Next has returned false on its own.
	finished bool
	// readerDone is set once errorCh yields; readerErr is surfaced after
	// buffered records are drained.
	readerDone bool
	readerErr  error
}

// Opens a streaming read session.
// Call Close when done consuming records.
func (s *StreamClient) ReadSession(ctx context.Context, opts *ReadOptions) (*ReadSession, error) {
	op := streamOp("read_session", BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	if err := s.basinClient.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	reader, err := s.newStreamReader(ctx, opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return &ReadSession{reader: reader}, nil
}

// Blocks until a record is available, the context is done, or the
// session encounters a fatal error. When it returns true, Record() yields
// the fetched record. When it returns false, call Err().
func (s *ReadSession) Next() bool {
	if s == nil || s.reader == nil || s.err != nil {
		return false
	}
	if s.closed.Load() {
		s.failIfClosedEarly()
		return false
	}

	if s.yieldPending() {
		return true
	}

	for {
		// Once the reader reports how it ended it has stopped producing, and
		// recordsCh closes right after. Records it already buffered were
		// counted in NextReadPosition, so deliver them before ending.
		errorCh := s.reader.errorCh
		if s.readerDone {
			errorCh = nil
		}

		select {
		case delivery, ok := <-s.reader.recordsCh:
			if !ok {
				s.end()
				return false
			}
			if s.closed.Load() {
				// Fetched but undelivered records are dropped (spec R9b).
				if len(delivery.records) > 0 {
					s.err = s.reader.op.fail(newSessionClosedError(nil), 0)
				} else {
					s.failIfClosedEarly()
				}
				return false
			}
			s.stashDelivery(delivery)
			if s.yieldPending() {
				return true
			}

		case err := <-errorCh:
			s.readerDone = true
			s.readerErr = err
		}
	}
}

// end finishes iteration once the reader has delivered everything it fetched.
func (s *ReadSession) end() {
	if !s.readerDone {
		select {
		case err := <-s.reader.errorCh:
			s.readerErr = err
		default:
		}
	}
	s.err = s.readerErr
	// The reader ended because the caller closed the session.
	if s.err == nil && s.closed.Load() && !s.reader.stoppedCleanly.Load() {
		s.err = s.reader.op.fail(newSessionClosedError(nil), 0)
	}
	s.finished = true
	s.Close()
}

// failIfClosedEarly fails iteration after a caller close and drops undelivered
// records (spec R9b), unless every fetched record was already delivered, in
// which case the reader's own end has locked in (spec R9). Close stops the
// reader, so recordsCh closes promptly; deciding only after it has keeps this
// check and the reader's outcome consistent.
func (s *ReadSession) failIfClosedEarly() {
	if s.finished || s.err != nil {
		return
	}
	undelivered := len(s.pending) > 0
	for delivery := range s.reader.recordsCh {
		undelivered = undelivered || len(delivery.records) > 0
	}
	if undelivered {
		s.err = s.reader.op.fail(newSessionClosedError(nil), 0)
		s.pending = nil
		return
	}
	s.end()
}

func (s *ReadSession) stashDelivery(delivery readDelivery) {
	s.pending = delivery.records
	s.pendingCaughtUpTail = delivery.caughtUpTail
	s.pendingConsumed = delivery.consumed
	s.pendingNext = delivery.next
	if len(s.pending) == 0 {
		s.finishDelivery()
	}
}

func (s *ReadSession) yieldPending() bool {
	if len(s.pending) == 0 {
		return false
	}
	s.current = s.pending[0]
	s.pending[0] = SequencedRecord{} // release references so consumed records can be collected
	s.pending = s.pending[1:]
	s.position.Store(&StreamPosition{SeqNum: s.current.SeqNum + 1, Timestamp: s.current.Timestamp})
	if len(s.pending) == 0 {
		s.finishDelivery()
	}
	return true
}

func (s *ReadSession) finishDelivery() {
	if s.pendingNext != nil {
		s.position.Store(s.pendingNext)
		s.pendingNext = nil
	}
	if s.pendingCaughtUpTail != nil {
		s.reader.caughtUp.setCaughtUp(*s.pendingCaughtUpTail)
		s.pendingCaughtUpTail = nil
	}
	if s.pendingConsumed != nil {
		close(s.pendingConsumed)
		s.pendingConsumed = nil
	}
}

// Returns the most recent record fetched by Next.
func (s *ReadSession) Record() SequencedRecord {
	return s.current
}

// Reports the terminal error (if any) that caused Next to stop.
func (s *ReadSession) Err() error {
	return s.err
}

// Stops the session. Unless iteration already ended on a stop condition or
// error, a pending or later Next returns false and Err returns
// a *SessionClosedError; records fetched but not yet returned are dropped.
func (s *ReadSession) Close() error {
	if s == nil || s.reader == nil {
		return nil
	}
	if s.closed.Swap(true) {
		return nil
	}
	return s.reader.Close()
}

// IsCaughtUp reports whether the session has fetched through its latest reported tail.
// It becomes false after a gap, a batch without a tail, a reconnect, or once
// iteration ends.
// Ignored command records count toward progress.
// Use [StreamClient.CheckTail] for the current stream tail.
func (s *ReadSession) IsCaughtUp() bool {
	if s == nil || s.reader == nil {
		return false
	}
	return s.reader.caughtUp.isCaughtUp()
}

// CaughtUp returns a future for the next caught-up state.
// It is ready immediately if the session is already caught up.
// It remains pending across reconnects.
// Call CaughtUp again after the session falls behind.
func (s *ReadSession) CaughtUp() *CaughtUpFuture {
	if s == nil || s.reader == nil {
		return &CaughtUpFuture{}
	}
	future := s.reader.caughtUp.newFuture()
	future.op = s.reader.op
	return future
}

// CaughtUpFuture represents one caught-up state.
type CaughtUpFuture struct {
	result *caughtUpResult
	op     opScope
}

// Wait returns the tail captured by the future.
// It returns the read error or a *SessionClosedError if the session ends first.
// Canceling ctx stops this call. The future can be waited on again.
func (f *CaughtUpFuture) Wait(ctx context.Context) (StreamPosition, error) {
	if f == nil || f.result == nil {
		return StreamPosition{}, newSessionClosedError(nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-f.result.done:
		return f.result.tail, f.op.fail(f.result.err, 0)
	default:
	}
	select {
	case <-f.result.done:
		return f.result.tail, f.op.fail(f.result.err, 0)
	case <-ctx.Done():
		return StreamPosition{}, f.op.fail(newAbortedError(ctx.Err()), 0)
	}
}

// Returns the position after the last record returned by Next, if known.
// Resuming from it reads every record Next has not yet returned. Ignored
// command records are included in this position. Safe to call concurrently
// with Next.
func (s *ReadSession) NextReadPosition() *StreamPosition {
	if s == nil {
		return nil
	}
	pos := s.position.Load()
	if pos == nil {
		return nil
	}
	copy := *pos
	return &copy
}

// Returns the last observed tail position, if known.
func (s *ReadSession) LastObservedTail() *StreamPosition {
	if s == nil || s.reader == nil {
		return nil
	}
	return s.reader.LastObservedTail()
}
