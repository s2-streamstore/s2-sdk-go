package s2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

const (
	defaultLinger = 5 * time.Millisecond
	// minBatchBytesRemaining is the smallest record, one with no body or
	// headers. A batch with less room than this is complete (spec A5).
	minBatchBytesRemaining = 8
)

// Producer appends records one at a time. It groups records into batches and
// sends them on an append session it opens and owns. Open one with
// [StreamClient.Producer].
type Producer struct {
	// op names the Producer in its errors (spec E7).
	op      opScope
	session *AppendSession
	config  producerConfig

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
	unackedRecords uint64
	ackedRecords   uint64

	closeOnce sync.Once
	closeErr  error
}

type producerConfig struct {
	linger          time.Duration
	maxBatchRecords int
	maxBatchBytes   uint64
	fencingToken    *string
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
	if err := s.basinClient.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if opts == nil {
		opts = &ProducerOptions{}
	}
	config, sessionOpts, err := applyProducerDefaults(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	sessionOpts, err = applyAppendSessionDefaults(sessionOpts, s.basinClient.retryConfig)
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
		nextMatchSeqNum: cloneUint64Ptr(opts.MatchSeqNum),
	}
	p.stop, p.cancelStop = context.WithCancel(context.Background())
	go p.watchSession()
	return p, nil
}

func applyProducerDefaults(opts *ProducerOptions) (producerConfig, *AppendSessionOptions, error) {
	config := producerConfig{
		linger:          defaultLinger,
		maxBatchRecords: MaxBatchRecords,
		maxBatchBytes:   MaxBatchMeteredBytes,
		fencingToken:    cloneStringPtr(opts.FencingToken),
	}
	if opts.Linger != nil {
		if *opts.Linger < 0 {
			return config, nil, newValidationError("Linger must not be negative")
		}
		config.linger = *opts.Linger
	}
	if opts.MaxBatchRecords < 0 || opts.MaxBatchRecords > MaxBatchRecords {
		return config, nil, newValidationError(fmt.Sprintf("MaxBatchRecords must be 1 to %d", MaxBatchRecords))
	}
	if opts.MaxBatchRecords > 0 {
		config.maxBatchRecords = opts.MaxBatchRecords
	}
	if opts.MaxBatchBytes != 0 {
		if opts.MaxBatchBytes < minBatchBytesRemaining || opts.MaxBatchBytes > MaxBatchMeteredBytes {
			return config, nil, newValidationError(fmt.Sprintf("MaxBatchBytes must be %d to %d", minBatchBytesRemaining, MaxBatchMeteredBytes))
		}
		config.maxBatchBytes = opts.MaxBatchBytes
	}
	if opts.FencingToken != nil && len(*opts.FencingToken) > MaxFencingTokenLength {
		return config, nil, newValidationError(fmt.Sprintf("fencing token exceeds %d bytes in length", MaxFencingTokenLength))
	}
	maxUnackedBytes := opts.MaxUnackedBytes
	if maxUnackedBytes == 0 {
		maxUnackedBytes = defaultMaxInflightBytes
	}
	// The batch waiting for records holds at most MaxBatchBytes, so sent
	// batches always have room (spec C2).
	if maxUnackedBytes < 2*config.maxBatchBytes {
		return config, nil, newValidationError("MaxUnackedBytes must be at least twice MaxBatchBytes")
	}
	return config, &AppendSessionOptions{
		MaxUnackedBytes: maxUnackedBytes,
		RetryConfig:     opts.RetryConfig,
		StreamConfig:    opts.StreamConfig,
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

func (p *Producer) submit(ctx context.Context, record AppendRecord) (*RecordTicket, error) {
	if !p.IsOpen() {
		return nil, p.closedError()
	}
	size, err := validateAppendInput(&AppendInput{Records: []AppendRecord{record}})
	if err != nil {
		return nil, err
	}
	if uint64(size) > p.config.maxBatchBytes {
		return nil, newValidationError(fmt.Sprintf("record size %d bytes exceeds MaxBatchBytes %d", size, p.config.maxBatchBytes))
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
		case <-ctx.Done():
			// The next Submit still waits for the ones before this one.
			go func() { <-prev; close(done) }()
			return nil, newAbortedSubmitError(ctx.Err())
		case <-p.stop.Done():
			go func() { <-prev; close(done) }()
			return nil, p.closedError()
		}
	}
	defer close(done)

	if err := p.reserve(ctx, size); err != nil {
		return nil, err
	}
	// Copy only once capacity is held, so waiting Submits hold no copies.
	record = cloneAppendRecords([]AppendRecord{record})[0]
	p.mu.Lock()
	defer p.mu.Unlock()
	// The session may have failed or been aborted while this Submit waited,
	// before watchSession saw it.
	if !p.closing && !p.session.IsOpen() {
		p.endLocked()
	}
	if p.closing || p.closed {
		p.session.capacity.release(size)
		return nil, p.closedErrorLocked()
	}
	if err := p.checkMatchSeqNumLocked(uint64(size)); err != nil {
		p.session.capacity.release(size)
		return nil, err
	}
	if p.partial != nil && !p.fitsLocked(uint64(size)) {
		p.sendLocked()
		// Sending fails once the session has failed or been aborted.
		if p.closed {
			p.session.capacity.release(size)
			return nil, p.closedErrorLocked()
		}
	}
	return p.acceptLocked(record, uint64(size)), nil
}

// reserve waits for size bytes of the session's capacity.
func (p *Producer) reserve(ctx context.Context, size int64) error {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopWaiting := context.AfterFunc(p.stop, cancel)
	defer stopWaiting()
	err := p.session.capacity.reserve(waitCtx, size)
	if err == nil {
		return nil
	}
	if p.stop.Err() == nil && !isSessionClosed(err) {
		return err
	}
	// The Producer is closing, or its session failed or was aborted. Wait
	// until the Producer has recorded its failure.
	<-p.stop.Done()
	return p.closedError()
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
		if p.config.linger > 0 {
			b.timer = time.AfterFunc(p.config.linger, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.partial == b && !p.closed {
					p.sendLocked()
				}
			})
		}
	}
	outcome := make(chan *recordOutcome, 1)
	b.records = append(b.records, record)
	b.outcomes = append(b.outcomes, outcome)
	b.bytes += size
	p.lingeringBytes += size
	p.unackedRecords++
	if p.config.linger == 0 || len(b.records) == p.config.maxBatchRecords || p.config.maxBatchBytes-b.bytes < minBatchBytesRemaining {
		p.sendLocked()
	}
	return &RecordTicket{ackCh: outcome, op: p.op}
}

// sendLocked submits the partial batch to the session (spec A5a). Caller
// must hold mu.
func (p *Producer) sendLocked() {
	b := p.partial
	if b == nil {
		return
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
		// Producer, so it fails as lingering records do.
		p.endLocked()
		return
	}
	p.partial = nil
	p.lingeringBytes -= b.bytes
	if p.nextMatchSeqNum != nil {
		*p.nextMatchSeqNum += uint64(len(b.records))
	}
	go p.settleSent(b, entry)
}

// settleSent waits for a sent batch's outcome and settles its records.
func (p *Producer) settleSent(b *producerBatch, entry *inflightEntry) {
	<-entry.settled
	b.waitForPrev()
	result := entry.result
	p.mu.Lock()
	if result.err != nil {
		p.endLocked()
	} else {
		n := uint64(len(b.records))
		p.ackedRecords += n
		if !p.closed {
			p.unackedRecords -= n
		}
	}
	p.mu.Unlock()
	b.settle(result.ack, result.err)
}

// watchSession closes the Producer as soon as its session closes, so a
// failure or abort reaches the Producer at once (spec A8b, A8c).
func (p *Producer) watchSession() {
	<-p.session.closeDone
	p.mu.Lock()
	defer p.mu.Unlock()
	p.endLocked()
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
	p.unackedRecords, p.lingeringBytes = 0, 0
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
	// batch before it has too.
	select {
	case <-last.done:
	case <-ctx.Done():
		return p.op.fail(newAbortedError(ctx.Err()), 0)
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

func (p *Producer) closedError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closedErrorLocked()
}

// closedErrorLocked reports a call the Producer won't handle, with its
// failure so far (spec E6). Caller must hold mu.
func (p *Producer) closedErrorLocked() error {
	return p.op.fail(newSessionClosedError(p.failure), 0)
}

// IsOpen reports whether the Producer accepts new records: true until Close
// is called or the Producer fails or is aborted.
func (p *Producer) IsOpen() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closing && !p.closed
}

// UnackedBytes returns the metered bytes of accepted records that await an
// outcome, including records in the partial batch. They count against
// MaxUnackedBytes. It is 0 once the Producer closes.
func (p *Producer) UnackedBytes() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0
	}
	return p.lingeringBytes + p.session.UnackedBytes()
}

// UnackedRecords returns the number of accepted records that await an
// outcome. It is 0 once the Producer closes.
func (p *Producer) UnackedRecords() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unackedRecords
}

// AckedRecords returns the number of records acknowledged so far.
func (p *Producer) AckedRecords() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ackedRecords
}

// LastAck returns the most recent batch ack, or nil before the first one.
func (p *Producer) LastAck() *AppendAck {
	return p.session.LastAck()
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
		return nil, makeProtocolError(errors.New("record ticket resolved without a payload"), "ticket")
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
