package s2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// Producer appends records one at a time. It groups records into batches and
// sends them on an append session it opens and owns. Open one with
// [StreamClient.Producer].
type Producer struct {
	// op names the Producer in its errors (spec E7).
	op      opScope
	session *AppendSession
	config  batchingConfig
	// afterFunc starts each batch's linger timer. Tests replace it.
	afterFunc func(time.Duration, func()) *time.Timer

	// waitTail is closed once the latest Submit has stopped waiting for
	// capacity. Each Submit waits on the one before it, so capacity is
	// granted in Submit order (spec A4a).
	waitMu   sync.Mutex
	waitTail chan struct{}

	// stop is canceled once the Producer is closing or closed, so a Submit
	// waiting for capacity fails.
	stop       context.Context
	cancelStop context.CancelFunc

	mu sync.Mutex
	// partial is the batch that accepted records wait in until it is sent.
	partial *producerBatch
	// last is the most recently started batch. Flush and Close wait on it.
	last *producerBatch
	// nextMatchSeqNum is the match_seq_num of the partial batch, or of the
	// next batch if there is none. It is nil if MatchSeqNum is not set.
	nextMatchSeqNum *uint64
	closing         bool
	closed          bool
	// failure is the Producer's failure, returned by Close (spec A8).
	failure        error
	lingeringBytes uint64
	// sentBytes counts batches sent to the session that await an outcome.
	// The Producer keeps its own counts and last ack, all under mu, so State
	// reads one consistent snapshot.
	sentBytes      uint64
	lastSent       *producerBatch
	unackedRecords uint64
	ackedRecords   uint64
	lastAck        *AppendAck

	closeOnce sync.Once
	closeErr  error
}

// producerBatch holds accepted records until they are sent as one batch and
// get its outcome.
type producerBatch struct {
	records     []AppendRecord
	outcomes    []chan *recordOutcome
	bytes       uint64
	matchSeqNum *uint64
	timer       *time.Timer
	// prev is the batch started before this one. Its records' tickets
	// settle first.
	prev *producerBatch
	// done is closed once every record's ticket has settled. err is the
	// batch's error, if any.
	done chan struct{}
	err  error
}

// Producer opens a [Producer] and the append session it sends batches on.
// Like opening an append session, it sends no request. Canceling ctx aborts
// the Producer and its session.
func (s *StreamClient) Producer(ctx context.Context, opts *ProducerOptions) (*Producer, error) {
	op := streamOp("producer", BasinName(s.basinClient.name), s.name, false).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if opts == nil {
		opts = &ProducerOptions{}
	}
	config, sessionOpts, err := applyProducerDefaults(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	sessionOpts, err = applyAppendSessionDefaults(sessionOpts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	session, err := s.openAppendSession(ctx, sessionOpts, op)
	if err != nil {
		return nil, err
	}
	p := &Producer{
		op:              op,
		session:         session,
		config:          config,
		afterFunc:       time.AfterFunc,
		nextMatchSeqNum: cloneUint64Ptr(opts.MatchSeqNum),
	}
	p.stop, p.cancelStop = context.WithCancel(context.Background())
	// Close the Producer as soon as its session closes, so a failure or abort
	// reaches it at once. The batches already sent settle first, so their
	// acks are counted before State reads closed or failed.
	session.afterClose(func() {
		p.mu.Lock()
		for !p.closed && p.lastSent != nil && !chanClosed(p.lastSent.done) {
			lastSent := p.lastSent
			p.mu.Unlock()
			<-lastSent.done
			p.mu.Lock()
		}
		p.endLocked()
		p.mu.Unlock()
	})
	return p, nil
}

func applyProducerDefaults(opts *ProducerOptions) (batchingConfig, *AppendSessionOptions, error) {
	config, err := newBatchingConfig(opts.Linger, opts.MaxBatchRecords, opts.MaxBatchBytes, opts.FencingToken)
	if err != nil {
		return config, nil, err
	}
	maxUnackedBytes := uint64(defaultMaxInflightBytes)
	if opts.MaxUnackedBytes != nil {
		maxUnackedBytes = *opts.MaxUnackedBytes
	}
	// The batch waiting for records holds at most MaxBatchBytes, so sent
	// batches always have room (spec C2).
	if maxUnackedBytes < 2*config.maxBatchBytes {
		return config, nil, newValidationError(fmt.Sprintf("MaxUnackedBytes must be at least twice MaxBatchBytes (%d), got %d", config.maxBatchBytes, maxUnackedBytes))
	}
	return config, &AppendSessionOptions{
		MaxUnackedBytes: new(maxUnackedBytes),
	}, nil
}

// Submit waits for capacity, accepts the record, and returns its
// [RecordTicket]. Records are accepted, batched, and appended in the order of
// Submit calls, and capacity is granted in that order. Canceling ctx while
// Submit waits accepts nothing and returns an [AbortedError]. If the Producer
// is closing or closed, Submit fails with a [SessionClosedError].
func (p *Producer) Submit(ctx context.Context, record AppendRecord) (*RecordTicket, error) {
	ticket, err := p.submit(ctx, record)
	return ticket, p.op.fail(err, 0)
}

// accepting reports whether the Producer and its session still accept
// records.
func (p *Producer) accepting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closing && !p.closed && !p.session.closing.Load() && p.session.pumpCtx.Err() == nil
}

func (p *Producer) submit(ctx context.Context, record AppendRecord) (*RecordTicket, error) {
	if !p.accepting() {
		return nil, p.closedAfterSessionEnd()
	}
	// Checked before copying, so an oversized record is rejected without
	// being copied.
	if _, err := p.config.validateRecord(record); err != nil {
		return nil, err
	}
	// Copied before the capacity wait, so the record that is validated,
	// counted against capacity, and sent is the one passed in (spec C10).
	record = cloneAppendRecord(record)
	size, err := p.config.validateRecord(record)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A canceled submit accepts nothing, even when capacity is free (spec T8).
	if err := ctx.Err(); err != nil {
		return nil, newAbortedSubmitError(err)
	}

	done := make(chan struct{})
	p.waitMu.Lock()
	prev := p.waitTail
	p.waitTail = done
	p.waitMu.Unlock()
	if prev != nil {
		select {
		case <-prev:
		case <-p.stop.Done():
			go func() { <-prev; close(done) }()
			return nil, p.closedAfterSessionEnd()
		case <-p.session.pumpCtx.Done():
			go func() { <-prev; close(done) }()
			return nil, p.closedAfterSessionEnd()
		case <-ctx.Done():
			// The next Submit still waits for the ones before this one.
			go func() { <-prev; close(done) }()
			if p.session.pumpCtx.Err() != nil || p.stop.Err() != nil || p.session.closing.Load() {
				return nil, p.closedAfterSessionEnd()
			}
			return nil, newAbortedSubmitError(ctx.Err())
		}
	}
	defer close(done)

	if err := p.reserve(ctx, size); err != nil {
		return nil, err
	}
	p.mu.Lock()
	// The session may have been aborted while this Submit waited, before
	// runPump recorded its failure. Release p.mu before waiting for pumpDone
	// so afterClose cannot deadlock and endLocked never runs before the
	// session records its failure.
	// A session that closed, failed or was aborted ends the Producer, which
	// closedAfterSessionEnd does once the session has recorded its failure.
	if !p.closing && !p.closed && (p.session.pumpCtx.Err() != nil || p.session.closing.Load()) {
		p.mu.Unlock()
		p.session.capacity.release(size)
		return nil, p.closedAfterSessionEnd()
	}
	if p.closing || p.closed {
		err := p.closedErrorLocked()
		p.mu.Unlock()
		p.session.capacity.release(size)
		return nil, err
	}
	if err := p.checkMatchSeqNumLocked(uint64(size)); err != nil {
		p.mu.Unlock()
		p.session.capacity.release(size)
		return nil, err
	}
	if p.partial != nil && !p.fitsLocked(uint64(size)) {
		if !p.sendLocked() {
			p.mu.Unlock()
			p.session.capacity.release(size)
			return nil, p.closedAfterSessionEnd()
		}
	}
	ticket := p.acceptLocked(record, uint64(size))
	p.mu.Unlock()
	return ticket, nil
}

// closedAfterSessionEnd ensures a Producer whose session has closed, failed,
// or been aborted has recorded its failure before returning
// SessionClosedError (spec A4c, A8b, A8c, E6). Caller must not hold p.mu.
func (p *Producer) closedAfterSessionEnd() error {
	for {
		pumpStopped := false
		if p.session.pumpCtx.Err() != nil {
			p.session.startPump()
			<-p.session.pumpDone
			pumpStopped = true
		}
		p.mu.Lock()
		if !pumpStopped && p.session.pumpCtx.Err() != nil {
			// Aborted between the outer check and acquiring p.mu; wait for
			// pumpDone outside p.mu so endLocked never runs before the
			// session records its failure.
			p.mu.Unlock()
			continue
		}
		if !p.closed && p.session.closing.Load() && (!p.closing || pumpStopped || p.session.failureSoFar() != nil) {
			if last := p.lastSent; last != nil && !chanClosed(last.done) {
				// Let the batches already sent settle first, so their acks
				// are counted before State reads closed or failed. The
				// session has settled them, so this wait is short.
				p.mu.Unlock()
				<-last.done
				continue
			}
			p.endLocked()
		}
		err := p.closedErrorLocked()
		p.mu.Unlock()
		return err
	}
}

// chanClosed reports whether ch is closed, without blocking.
func chanClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// reserve waits for size bytes of the session's capacity.
func (p *Producer) reserve(ctx context.Context, size int64) error {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopWaiting := context.AfterFunc(p.stop, cancel)
	defer stopWaiting()
	stopOnAbort := context.AfterFunc(p.session.pumpCtx, cancel)
	defer stopOnAbort()
	err := p.session.capacity.reserve(waitCtx, size)
	if err == nil {
		return nil
	}
	if p.stop.Err() == nil && p.session.pumpCtx.Err() == nil && !isSessionClosed(err) {
		return err
	}
	// The Producer is closing, or its session failed or was aborted. Wait
	// until the Producer has recorded its failure.
	return p.closedAfterSessionEnd()
}

// fitsLocked reports whether a record of size bytes fits in the partial
// batch. Caller must hold mu.
func (p *Producer) fitsLocked(size uint64) bool {
	b := p.partial
	return b != nil && len(b.records) < p.config.maxBatchRecords && b.bytes+size <= p.config.maxBatchBytes
}

// checkMatchSeqNumLocked fails a record that would make its batch end past
// the largest uint64, accepting nothing (spec A5). Caller must hold mu.
func (p *Producer) checkMatchSeqNumLocked(size uint64) error {
	if p.nextMatchSeqNum == nil {
		return nil
	}
	start, count := *p.nextMatchSeqNum, uint64(1)
	if p.fitsLocked(size) {
		count += uint64(len(p.partial.records))
	} else if p.partial != nil {
		start += uint64(len(p.partial.records))
	}
	if count > math.MaxUint64-start {
		return newValidationError("match_seq_num would exceed the largest uint64")
	}
	return nil
}

// acceptLocked adds the record to the partial batch, which it fits in, and
// sends the batch once it is complete (spec A5). Caller must hold mu.
func (p *Producer) acceptLocked(record AppendRecord, size uint64) *RecordTicket {
	b := p.partial
	if b == nil {
		b = &producerBatch{
			matchSeqNum: cloneUint64Ptr(p.nextMatchSeqNum),
			prev:        p.last,
			done:        make(chan struct{}),
		}
		p.partial, p.last = b, b
	}
	outcome := make(chan *recordOutcome, 1)
	b.records = append(b.records, record)
	b.outcomes = append(b.outcomes, outcome)
	b.bytes += size
	p.lingeringBytes += size
	p.unackedRecords++
	if len(b.records) == p.config.maxBatchRecords || p.config.maxBatchBytes-b.bytes < MinRecordMeteredBytes {
		p.sendLocked()
	} else if b.timer == nil {
		// Linger starts with the batch's first record, unless that record
		// fills it. A linger of 0 still sends from the timer, so records
		// submitted before it runs join the batch (spec A5).
		b.timer = p.afterFunc(p.config.linger, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.partial == b && !p.closed {
				p.sendLocked()
			}
		})
	}
	return &RecordTicket{ackCh: outcome, op: p.op}
}

// sendLocked submits the partial batch to the session (spec A5a) and reports
// whether it could do so. Caller must hold mu.
func (p *Producer) sendLocked() bool {
	b := p.partial
	if b == nil {
		return true
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	input := &AppendInput{
		Records:      b.records,
		MatchSeqNum:  b.matchSeqNum,
		FencingToken: p.config.fencingToken,
	}
	entry, err := p.session.enqueueReservedEntry(input, int64(b.bytes))
	if err != nil {
		// The session failed or was aborted. The batch still waits in the
		// Producer, so it fails as lingering records do — once any earlier
		// sent batch has settled and updated State (spec A9).
		if p.lastSent == nil || chanClosed(p.lastSent.done) {
			p.endLocked()
		}
		return false
	}
	p.partial = nil
	p.lastSent = b
	p.lingeringBytes -= b.bytes
	p.sentBytes += b.bytes
	if p.nextMatchSeqNum != nil {
		*p.nextMatchSeqNum += uint64(len(b.records))
	}
	go p.settleSent(b, entry)
	return true
}

// settleSent waits for a sent batch's outcome and settles its records.
func (p *Producer) settleSent(b *producerBatch, entry *inflightEntry) {
	<-entry.settled
	b.waitForPrev()
	result := entry.result
	p.mu.Lock()
	if result.err != nil {
		p.endLocked()
	} else if !p.closed {
		n := uint64(len(b.records))
		p.ackedRecords += n
		p.unackedRecords -= n
		p.sentBytes -= b.bytes
		if result.ack != nil {
			p.lastAck = new(*result.ack)
		}
		if p.closing && p.unackedRecords == 0 && p.partial == nil {
			// The final ack of a closing Producer closes it, before its
			// records settle.
			p.endLocked()
		}
	}
	p.mu.Unlock()
	b.settle(result.ack, result.err)
}

// endLocked closes the Producer once its session has closed, failed, or been
// aborted. Records in the partial batch fail with SessionClosedError (spec
// A6a, A8b). Caller must hold mu.
func (p *Producer) endLocked() {
	if p.closed {
		return
	}
	p.closed = true
	failure := p.session.failureSoFar()
	if failure == nil && p.partial != nil && p.session.parentCtx.Err() != nil {
		// The session had nothing pending when aborted, but records were
		// waiting in the partial batch (spec A8).
		failure = p.op.fail(newAbortedError(abortCause(p.session.parentCtx)), 0)
	}
	p.failure = failure
	// Zero the unacked counts before any record settles (spec A9).
	p.unackedRecords, p.lingeringBytes, p.sentBytes = 0, 0, 0
	if b := p.partial; b != nil {
		p.partial = nil
		if b.timer != nil {
			b.timer.Stop()
		}
		err := p.closedErrorLocked()
		go func() {
			b.waitForPrev()
			b.settle(nil, err)
		}()
	}
	p.cancelStop()
}

// waitForPrev waits until the batch before b has settled its records.
func (b *producerBatch) waitForPrev() {
	if b.prev != nil {
		<-b.prev.done
		// Drop the reference so settled batches can be collected.
		b.prev = nil
	}
}

// settle gives each record in the batch its outcome: its own RecordAck, or
// the batch's error (spec A6).
func (b *producerBatch) settle(ack *AppendAck, err error) {
	for i, outcome := range b.outcomes {
		if err != nil {
			outcome <- &recordOutcome{err: err}
		} else {
			outcome <- &recordOutcome{ack: &RecordAck{SeqNum: ack.Start.SeqNum + uint64(i), Batch: *ack}}
		}
		close(outcome)
	}
	b.err = err
	close(b.done)
}

// Flush sends the partial batch, if any, and waits until every record
// accepted before the call is acknowledged. It returns nil once they all
// are, even if the Producer has since closed or failed. If any of them
// fails, Flush returns the Producer's failure. Canceling ctx ends only the
// wait and returns an [AbortedError].
func (p *Producer) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if !p.closed {
		p.sendLocked()
	}
	last := p.last
	p.mu.Unlock()
	if last == nil {
		return nil
	}
	// Records settle in order, so once the last batch has settled, every
	// batch before it has too. An outcome that is already in wins over a
	// canceled ctx, as for Ack (spec A6, A7).
	select {
	case <-last.done:
	default:
		select {
		case <-last.done:
		case <-ctx.Done():
			return p.op.fail(newAbortedError(ctx.Err()), 0)
		}
	}
	if last.err == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failure != nil {
		return p.failure
	}
	return last.err
}

// Close sends the partial batch, if any, waits until every accepted record
// has an outcome, and closes the Producer and its session. It returns the
// Producer's failure, if any. Submit fails once Close is called. Every call
// returns the same result.
func (p *Producer) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closing = true
		if !p.closed {
			p.sendLocked()
		}
		if !p.closed && p.unackedRecords == 0 {
			// With nothing pending the Producer closes or fails at once,
			// never closing (spec A8a, A9).
			p.endLocked()
		}
		last := p.last
		p.mu.Unlock()
		p.cancelStop()

		_ = p.session.Close()
		if last != nil {
			<-last.done
		}

		p.mu.Lock()
		p.endLocked()
		p.closeErr = p.failure
		p.mu.Unlock()
	})
	return p.closeErr
}

// closedErrorLocked reports a call the Producer won't handle, with its
// failure so far (spec E6). Caller must hold mu.
func (p *Producer) closedErrorLocked() error {
	return p.op.fail(newSessionClosedError(p.failure), 0)
}

// Snapshot of a [Producer], returned by [Producer.State]. Every field is from
// the same moment.
type ProducerState struct {
	// Lifecycle status.
	Status AppendSessionStatus
	// Error the Producer failed with, the same one Close returns. Set only
	// when Status is AppendSessionStatusFailed.
	Failure error
	// Metered bytes of accepted records awaiting acknowledgement, including
	// any partial batch, counted against MaxUnackedBytes. 0 once closed or
	// failed.
	UnackedBytes uint64
	// Accepted records awaiting acknowledgement. 0 once closed or failed.
	UnackedRecords uint64
	// Records acknowledged so far.
	AckedRecords uint64
	// Most recent batch acknowledgement, or nil if there is none yet.
	LastAck *AppendAck
}

// State returns a snapshot of the Producer. It doesn't block, and it is safe
// to call from any goroutine.
func (p *Producer) State() ProducerState {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := ProducerState{
		Status:         AppendSessionStatusOpen,
		UnackedBytes:   p.lingeringBytes + p.sentBytes,
		UnackedRecords: p.unackedRecords,
		AckedRecords:   p.ackedRecords,
	}
	if p.lastAck != nil {
		state.LastAck = new(*p.lastAck)
	}
	switch {
	case p.closed && p.failure != nil:
		state.Status, state.Failure = AppendSessionStatusFailed, p.failure
	case p.closed:
		state.Status = AppendSessionStatusClosed
	case p.closing:
		state.Status = AppendSessionStatusClosing
	}
	return state
}

// RecordTicket is an accepted record's handle. Its Ack method waits for the
// record's outcome.
type RecordTicket struct {
	ackCh   <-chan *recordOutcome
	outcome ticketOutcome[recordOutcome]
	op      opScope
}

// Ack waits until the record is durable and returns its [RecordAck], or the
// error that ended its batch. Every call returns the same outcome. Canceling
// ctx stops only this wait.
func (t *RecordTicket) Ack(ctx context.Context) (*RecordAck, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	outcome, err := t.outcome.await(ctx, t.ackCh)
	if err != nil {
		return nil, t.op.fail(err, 0)
	}
	if outcome == nil {
		return nil, t.op.fail(makeProtocolError(errors.New("record ticket resolved without a payload"), "ticket"), 0)
	}
	return outcome.ack, outcome.err
}

// RecordAck acknowledges one appended record.
type RecordAck struct {
	// SeqNum is the record's sequence number.
	SeqNum uint64
	// Batch is the ack for the batch the record was appended in.
	Batch AppendAck
}

type recordOutcome struct {
	ack *RecordAck
	err error
}
