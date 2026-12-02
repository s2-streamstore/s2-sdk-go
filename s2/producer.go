package s2

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// Producer provides per-record append semantics on top of a batched AppendSession.
//   - submit(record) returns a [RecordSubmitFuture] that resolves once the record
//     has been accepted (written to the batcher). Each Producer applies the
//     AppendSession byte limit before batching and holds it until acknowledgment.
//   - ticket.Ack() returns an IndexedAppendAck that resolves once the record is durable.
//   - Flush() establishes a reusable durability boundary without closing the producer.
type Producer struct {
	// op names the Producer in its errors (spec E7).
	op           opScope
	batcher      *Batcher
	session      appendSessionAPI
	capacity     *capacityTracker
	parentCtx    context.Context
	ctx          context.Context
	cancel       context.CancelFunc
	submitCtx    context.Context
	cancelSubmit context.CancelCauseFunc
	submitMu     sync.Mutex
	ackWG        sync.WaitGroup
	consumerDone chan struct{}
	errMu        sync.RWMutex
	terminalErr  error
	appendErr    error
	closing      atomic.Bool
	closeOnce    sync.Once
	closeDone    chan struct{}
	closeErr     error
}

type appendSessionAPI interface {
	submitAsync(input *AppendInput) (*submitFuture, error)
	Close() error
}

type producerCapacityProvider interface {
	producerMaxInflightBytes() int64
}

type producerPermit struct {
	capacity *capacityTracker
	bytes    atomic.Int64
}

func newProducerPermit(capacity *capacityTracker, bytes int64) *producerPermit {
	permit := &producerPermit{capacity: capacity}
	permit.bytes.Store(bytes)
	return permit
}

func (p *producerPermit) take() int64 {
	if p == nil {
		return 0
	}
	return p.bytes.Swap(0)
}

func (p *producerPermit) release() {
	if bytes := p.take(); bytes > 0 {
		p.capacity.release(bytes)
	}
}

func releaseProducerPermits(meta []recordMeta) {
	// A batch can contain up to 1,000 records. Return its capacity with one
	// tracker wakeup instead of broadcasting once per record.
	var capacity *capacityTracker
	var bytes int64
	release := func() {
		if capacity != nil && bytes > 0 {
			capacity.release(bytes)
		}
	}

	for _, record := range meta {
		if record.permit == nil {
			continue
		}
		reserved := record.permit.take()
		if reserved == 0 {
			continue
		}
		if capacity != nil && capacity != record.permit.capacity {
			release()
			bytes = 0
		}
		capacity = record.permit.capacity
		bytes += reserved
	}
	release()
}

// Create a new [Producer]. Each Producer independently limits unacknowledged
// payload to the supplied session's configured MaxUnackedBytes.
func NewProducer(ctx context.Context, batcher *Batcher, session *AppendSession) *Producer {
	return newProducerWithSession(ctx, batcher, session)
}

func newProducerWithSession(ctx context.Context, batcher *Batcher, session appendSessionAPI) *Producer {
	if ctx == nil {
		ctx = context.Background()
	}
	prodCtx, cancel := context.WithCancel(ctx)
	submitCtx, cancelSubmit := context.WithCancelCause(prodCtx)
	maxInflightBytes := int64(defaultMaxInflightBytes)
	if provider, ok := session.(producerCapacityProvider); ok {
		maxInflightBytes = provider.producerMaxInflightBytes()
	}

	var op opScope
	if s, ok := session.(*AppendSession); ok {
		op = s.op
		op.operation = "producer"
	}
	p := &Producer{
		op:           op,
		batcher:      batcher,
		session:      session,
		capacity:     newCapacityTracker(maxInflightBytes),
		parentCtx:    ctx,
		ctx:          prodCtx,
		cancel:       cancel,
		submitCtx:    submitCtx,
		cancelSubmit: cancelSubmit,
		consumerDone: make(chan struct{}),
		closeDone:    make(chan struct{}),
	}
	context.AfterFunc(batcher.ctx, func() {
		cause := batcher.shutdownCause()
		cancelSubmit(cause)
		if !isSessionClosed(cause) {
			p.recordTerminalError(cause)
		}
	})
	context.AfterFunc(prodCtx, func() {
		if !p.closing.Load() {
			p.recordTerminalError(prodCtx.Err())
		}
	})

	go p.consumeBatches()

	return p
}

// Submit a single record for appending.
// Returns a [RecordSubmitFuture] that resolves to a RecordSubmitTicket once the record has been
// accepted. Blocks if the underlying [AppendSession] is at capacity.
func (p *Producer) Submit(record AppendRecord) (*RecordSubmitFuture, error) {
	future, err := p.submit(record)
	return future, p.op.fail(err, 0)
}

func (p *Producer) submit(record AppendRecord) (*RecordSubmitFuture, error) {
	if err := p.terminalError(); err != nil {
		return nil, err
	}
	if p.closing.Load() {
		return nil, newSessionClosedError(nil)
	}
	if err := p.ctx.Err(); err != nil {
		return nil, p.recordTerminalError(err)
	}

	recordBytes := MeteredPayloadBytes(record)
	if recordBytes > p.batcher.opts.MaxMeteredBytes {
		return nil, newValidationError("record exceeds max batch bytes")
	}

	p.submitMu.Lock()
	defer p.submitMu.Unlock()

	reserved, err := p.capacity.tryReserve(p.submitCtx, int64(recordBytes))
	if err != nil {
		return nil, p.mapSubmitError(err)
	}
	if !reserved {
		// Capacity can be held by the current partial batch. Flush it before
		// waiting so those records can reach the session and free their permits.
		if err := p.batcher.flushForBackpressure(); err != nil {
			return nil, p.mapSubmitError(err)
		}
		if err := p.capacity.reserve(p.submitCtx, int64(recordBytes)); err != nil {
			return nil, p.mapSubmitError(err)
		}
	}
	permit := newProducerPermit(p.capacity, int64(recordBytes))

	if err := p.terminalError(); err != nil {
		permit.release()
		return nil, err
	}
	if p.closing.Load() {
		permit.release()
		return nil, newSessionClosedError(nil)
	}
	if err := p.ctx.Err(); err != nil {
		permit.release()
		return nil, p.recordTerminalError(err)
	}

	ticketCh := make(chan *RecordSubmitTicket, 1)
	resultCh := make(chan *producerOutcome, 1)

	if err := p.batcher.addWithPermit(record, resultCh, permit); err != nil {
		permit.release()
		if isSessionClosed(err) {
			if terminalErr := p.terminalError(); terminalErr != nil {
				return nil, terminalErr
			}
		}
		return nil, err
	}
	ticketCh <- &RecordSubmitTicket{ackCh: resultCh, op: p.op}

	return &RecordSubmitFuture{ticketCh: ticketCh}, nil
}

func (p *Producer) mapSubmitError(err error) error {
	if terminalErr := p.terminalError(); terminalErr != nil {
		return terminalErr
	}
	if p.closing.Load() {
		return newSessionClosedError(nil)
	}
	if cause := context.Cause(p.submitCtx); cause != nil {
		if isSessionClosed(cause) {
			return newSessionClosedError(nil)
		}
		return p.recordTerminalError(cause)
	}
	return err
}

// Flush forces buffered records to be emitted and waits until every record
// ordered before the barrier is durably acknowledged or one fails. Records
// ordered after the barrier are excluded, and the Producer remains usable
// after a successful Flush.
//
// Submit and Flush are ordered by the Batcher: a Submit that has completed
// before Flush begins is covered, while calls made concurrently may land on
// either side. An empty Flush succeeds without issuing an append. Canceling ctx
// stops this call's wait, while ordering and draining the barrier continue in
// the background. If a covered append fails, the error is terminal, closes the
// Producer, and is returned by subsequent Submit, Flush, and Close calls.
// Canceling the Producer's parent context does not fail an ordered barrier
// whose covered records were all durably acknowledged.
// Unlike [Batcher.Flush], this method waits for durable acknowledgments.
func (p *Producer) Flush(ctx context.Context) error {
	return p.op.fail(p.flush(ctx), 0)
}

func (p *Producer) flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return newAbortedError(err)
	}
	if err := p.terminalError(); err != nil {
		return p.waitForTerminalDrain(ctx, err)
	}
	if p.closing.Load() {
		return newSessionClosedError(nil)
	}
	if err := p.ctx.Err(); err != nil {
		terminalErr := p.recordTerminalError(err)
		return p.waitForTerminalDrain(ctx, terminalErr)
	}

	barrier := make(chan error, 1)
	ordered := make(chan error, 1)
	go func() {
		err := p.batcher.flushBarrier(barrier)
		if err != nil && !isSessionClosed(err) {
			err = p.recordTerminalError(err)
		}
		ordered <- err
	}()

	select {
	case err := <-ordered:
		if err == nil {
			break
		}
		if isSessionClosed(err) {
			if terminalErr := p.terminalError(); terminalErr != nil {
				return p.waitForTerminalDrain(ctx, terminalErr)
			}
			return err
		}
		return p.waitForTerminalDrain(ctx, err)
	case <-ctx.Done():
		return newAbortedError(ctx.Err())
	}

	select {
	case err := <-barrier:
		return err
	case <-ctx.Done():
		return newAbortedError(ctx.Err())
	}
}

func (p *Producer) consumeBatches() {
	defer close(p.consumerDone)

	for batch := range p.batcher.Batches() {
		if batch.Input != nil {
			p.processBatch(batch)
		}
		if batch.barrier != nil {
			p.ackWG.Wait()
			batch.barrier <- p.appendError()
		}
	}
	p.ackWG.Wait()
}

// ownedSubmitter is implemented by sessions that can skip the defensive deep
// clone for inputs the caller exclusively owns.
type ownedSubmitter interface {
	submitOwned(input *AppendInput) (*submitFuture, error)
}

func (p *Producer) processBatch(batch *BatchOutput) {
	if err := p.terminalError(); err != nil {
		p.dispatchBatchError(batch.recordMeta, err)
		return
	}

	// The batcher deep-cloned every record on Add and this batch is its sole
	// reference, so the session does not need to clone them again.
	var (
		future *submitFuture
		err    error
	)
	if owned, ok := p.session.(ownedSubmitter); ok {
		future, err = owned.submitOwned(batch.Input)
	} else {
		future, err = p.session.submitAsync(batch.Input)
	}
	if err != nil {
		p.resolveSynchronousBatchError(batch.recordMeta, err)
		return
	}

	ticket, err := p.waitForBatchSubmission(future)
	if err != nil {
		p.resolveSynchronousBatchError(batch.recordMeta, err)
		return
	}

	p.ackWG.Add(1)
	go func() {
		defer p.ackWG.Done()

		ack, err := p.waitForBatchAck(ticket)
		if err != nil {
			p.recordTerminalError(err)
			p.dispatchBatchError(batch.recordMeta, err)
			return
		}

		p.resolveBatchAck(batch.recordMeta, ack)
	}()
}

// sessionFailure returns the session's failure carried by a batch's
// SessionClosedError, so the Producer and Flush fail with the session's
// failure whichever batch reports first (spec A8). Any other error is
// returned as is.
func sessionFailure(err error) error {
	var closed *SessionClosedError
	if errors.As(err, &closed) && closed.Failure() != nil {
		return closed.Failure()
	}
	return err
}

func (p *Producer) waitForBatchSubmission(future *submitFuture) (*Ticket, error) {
	// Keeps the session's result if it settled the batch, else withdraws it.
	return future.Wait(p.ctx)
}

func (p *Producer) waitForBatchAck(ticket *Ticket) (*AppendAck, error) {
	result := func(outcome *inflightResult, ok bool) (*AppendAck, error) {
		if !ok || outcome == nil {
			return nil, makeProtocolError(errors.New("batch submit ticket resolved without a payload"), "ticket")
		}
		return outcome.ack, outcome.err
	}

	// The session settles every batch it accepted, even after a later batch
	// fails and the Producer cancels itself, so only the caller's context
	// ends this wait (spec A6d).
	select {
	case outcome, ok := <-ticket.ackCh:
		return result(outcome, ok)
	case <-p.parentCtx.Done():
		// Drain a result that was already ready before falling back to the
		// Producer's sticky terminal cause, matching ordered session shutdown.
		select {
		case outcome, ok := <-ticket.ackCh:
			return result(outcome, ok)
		default:
			return nil, p.recordTerminalError(p.parentCtx.Err())
		}
	}
}

func (p *Producer) resolveBatchAck(meta []recordMeta, ack *AppendAck) {
	releaseProducerPermits(meta)
	for _, m := range meta {
		indexedAck := &IndexedAppendAck{
			batchAck: ack,
			index:    uint64(m.index),
		}
		m.resolve(&producerOutcome{indexedAck: indexedAck})
	}
}

func (p *Producer) resolveSynchronousBatchError(meta []recordMeta, err error) {
	// Establish the failure before waiting so cancellation releases any earlier
	// ticket waits. recordTerminalError preserves a cause already observed by an
	// earlier batch and fans the chosen cause out to the remaining tickets.
	terminalErr := p.recordTerminalError(err)
	p.ackWG.Wait()
	if isSessionClosed(err) {
		// The session refused the batch, so its records were not appended
		// and keep the session's outcome (spec A6a).
		terminalErr = err
	}
	p.dispatchBatchError(meta, terminalErr)
}

func (p *Producer) dispatchBatchError(meta []recordMeta, err error) {
	p.errMu.Lock()
	if p.appendErr == nil {
		p.appendErr = sessionFailure(err)
	}
	p.errMu.Unlock()

	releaseProducerPermits(meta)
	for _, m := range meta {
		m.resolve(&producerOutcome{err: err})
	}
}

func (p *Producer) appendError() error {
	p.errMu.RLock()
	defer p.errMu.RUnlock()
	return p.appendErr
}

func (p *Producer) terminalError() error {
	p.errMu.RLock()
	defer p.errMu.RUnlock()
	return p.terminalErr
}

func (p *Producer) recordTerminalError(err error) error {
	if err == nil {
		return nil
	}
	// Canceling the Producer's context aborts it (spec A8c).
	err = abortedOnCancel(sessionFailure(err))

	p.errMu.Lock()
	first := p.terminalErr == nil
	if first {
		p.terminalErr = err
	}
	terminalErr := p.terminalErr
	p.errMu.Unlock()

	if first {
		// Closing seals records that were already accepted into the Batcher and
		// makes later submissions fail. Canceling the producer context also
		// releases every outstanding ticket wait so they receive this same cause.
		p.closing.Store(true)
		p.cancelSubmit(err)
		p.capacity.Close()
		p.cancel()
		// This must be asynchronous because the consumer may need to drain a
		// bounded batch channel for the batcher close to finish.
		go func() { _ = p.batcher.close() }()
	}

	return terminalErr
}

func (p *Producer) waitForTerminalDrain(ctx context.Context, terminalErr error) error {
	select {
	case <-p.consumerDone:
		return terminalErr
	case <-ctx.Done():
		return newAbortedError(ctx.Err())
	}
}

// Stops the producer, flushes pending batches, and waits for in-flight acks.
// Close blocks until in-flight work completes or the producer context is
// canceled. It returns a terminal append error when one closed the Producer.
// Close does not close the supplied AppendSession.
func (p *Producer) Close() error {
	p.closeOnce.Do(func() {
		p.closing.Store(true)
		p.cancelSubmit(newSessionClosedError(nil))
		p.capacity.Close()
		if err := p.batcher.close(); err != nil {
			p.recordTerminalError(err)
		}
		<-p.consumerDone

		// Check before calling cancel so a parent-context cancellation remains
		// distinguishable from this method's normal cleanup cancellation.
		if err := p.ctx.Err(); err != nil && p.terminalError() == nil {
			p.recordTerminalError(err)
		}
		p.cancel()
		p.closeErr = p.terminalError()
		close(p.closeDone)
	})
	<-p.closeDone
	return p.op.fail(p.closeErr, 0)
}

// Represents a pending single-record submission to a [Producer].
type RecordSubmitFuture struct {
	ticketCh <-chan *RecordSubmitTicket
}

// Blocks until the record is accepted and returns a [RecordSubmitTicket].
func (f *RecordSubmitFuture) Wait(ctx context.Context) (*RecordSubmitTicket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// An accepted record's ticket is ready at once; return it even if ctx
	// is already done.
	select {
	case ticket := <-f.ticketCh:
		return ticket, nil
	default:
	}
	select {
	case ticket := <-f.ticketCh:
		return ticket, nil
	case <-ctx.Done():
		return nil, newAbortedError(ctx.Err())
	}
}

// Returned after a record is accepted by the [Producer].
// Use [RecordSubmitTicket.Ack] to wait for the record to become durable.
type RecordSubmitTicket struct {
	ackCh   <-chan *producerOutcome
	outcome ticketOutcome[producerOutcome]
	op      opScope
}

// Blocks until the record is durable and returns the [IndexedAppendAck].
// Every call returns the same outcome.
func (t *RecordSubmitTicket) Ack(ctx context.Context) (*IndexedAppendAck, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	outcome, err := t.outcome.await(ctx, t.ackCh)
	if err != nil {
		return nil, t.op.fail(err, 0)
	}
	if outcome == nil {
		return nil, makeProtocolError(errors.New("record submit ticket resolved without a payload"), "ticket")
	}
	if outcome.err != nil {
		return nil, t.op.fail(outcome.err, 0)
	}
	return outcome.indexedAck, nil
}

// Represents the acknowledgment for a single record within a batch.
type IndexedAppendAck struct {
	batchAck *AppendAck
	index    uint64
}

// Returns the underlying batch [AppendAck].
func (a *IndexedAppendAck) BatchAppendAck() *AppendAck {
	return a.batchAck
}

// Returns the sequence number assigned to this specific record.
func (a *IndexedAppendAck) SeqNum() uint64 {
	return a.batchAck.Start.SeqNum + a.index
}

type producerOutcome struct {
	indexedAck *IndexedAppendAck
	err        error
}
