package s2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	appendAckChannelBuffer  = 20
	appendSessionAckContext = "append session ack"
)

// AppendSession provides ordered, pipelined appends with automatic retries.
type AppendSession struct {
	streamClient *StreamClient
	options      *AppendSessionOptions

	inflightQueue []*inflightEntry
	// lastEntry is the most recently accepted batch, which Flush waits on.
	lastEntry   *inflightEntry
	inflightMu  sync.RWMutex
	sessionRefs map[*transportAppendSession]int
	capacity    *capacityTracker

	currentSession *transportAppendSession
	sessionMu      sync.RWMutex
	// failuresPending counts claimed session failures not yet resolved into
	// a retry or a terminal error; the pump does not reconnect meanwhile.
	failuresPending atomic.Int32

	// op names the session in its errors (spec E7).
	op opScope
	// parentCtx is the context the session was opened with, bound to the
	// client; canceling it or closing the client aborts the session (spec A8c,
	// C12).
	parentCtx context.Context
	// releaseClient stops watching the client once the pump stops.
	releaseClient func()
	pumpCtx       context.Context
	pumpCancel    context.CancelFunc
	pumpDone      chan struct{}
	// pumpOnce starts the pump on the first accepted batch, or marks it as
	// never started when the session closes unused (spec A3).
	pumpOnce sync.Once

	readWG sync.WaitGroup

	closing       atomic.Bool
	closeDone     chan struct{}
	closeDoneOnce sync.Once
	// closeHook runs once the session has closed; closeHookMu guards it and
	// closeSignalled.
	closeHookMu    sync.Mutex
	closeHook      func()
	closeSignalled bool

	closed    bool
	closedMu  sync.RWMutex
	closeOnce sync.Once
	// failure is the session's failure, returned by Close (spec A8a, A9).
	failure error

	// stateMu guards the A9 state that State reads, including closed and
	// failure, which are written while holding it.
	stateMu           sync.RWMutex
	lastAckedPosition *AppendAck
	unackedBytes      uint64
	unackedBatches    uint64
	ackedBatches      uint64

	// submitTail is closed once the most recent submission has been queued
	// or has failed; each submission waits on its predecessor's.
	submitTail chan struct{}
	submitMu   sync.Mutex

	wakeup            chan struct{}
	currentAttempt    int
	retryAt           time.Time
	advisedReconnects advisedReconnects
	// idleSince is when the last pending batch was acked while a request
	// was open; zero while batches are pending.
	idleSince time.Time
}

// appendIdleTimeout is how long an append request stays open with nothing
// pending (spec A3).
const appendIdleTimeout = 90 * time.Second

// Creates an append session that guarantees ordering of submissions.
// Use this to coordinate high-throughput, sequential appends with backpressure.
// Canceling ctx aborts the session, failing every pending batch, so pass a
// context that lasts as long as the session. Call Close to end it cleanly.
func (s *StreamClient) AppendSession(ctx context.Context, opts *AppendSessionOptions) (*AppendSession, error) {
	op := streamOp("append_session", BasinName(s.basinClient.name), s.name, false).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return nil, op.fail(err, 0)
	}
	opts, err := applyAppendSessionDefaults(opts)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return s.openAppendSession(ctx, opts, op)
}

// openAppendSession opens a session with validated options. op names the
// session in its errors.
func (s *StreamClient) openAppendSession(ctx context.Context, opts *AppendSessionOptions, op opScope) (*AppendSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, releaseClient, err := op.life.bind(ctx)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	pumpCtx, pumpCancel := context.WithCancel(ctx)

	session := &AppendSession{
		streamClient:  s,
		options:       opts,
		capacity:      newCapacityTracker(*opts.MaxUnackedBytes),
		sessionRefs:   make(map[*transportAppendSession]int),
		op:            op,
		parentCtx:     ctx,
		releaseClient: releaseClient,
		pumpCtx:       pumpCtx,
		pumpCancel:    pumpCancel,
		pumpDone:      make(chan struct{}),
		closeDone:     make(chan struct{}),
		wakeup:        make(chan struct{}, 1),
	}

	// Opening starts no goroutine: the pump starts with the first accepted
	// batch, or when ctx is canceled, to close the session (spec A3, A8c).
	context.AfterFunc(ctx, session.startPump)
	// A write blocked on flow control does not see the pump's context, so
	// close the requests to unblock it (spec A8c, T10).
	context.AfterFunc(pumpCtx, session.closeRequests)

	return session, nil
}

func (r *AppendSession) startPump() {
	r.pumpOnce.Do(func() { go r.runPump() })
}

// closeRequests closes the open request and every request with batches sent
// on it.
func (r *AppendSession) closeRequests() {
	r.inflightMu.Lock()
	sessions := make([]*transportAppendSession, 0, len(r.sessionRefs)+1)
	for session := range r.sessionRefs {
		sessions = append(sessions, session)
	}
	r.inflightMu.Unlock()
	r.sessionMu.RLock()
	sessions = append(sessions, r.currentSession)
	r.sessionMu.RUnlock()
	r.closeAllSessions(sessions)
}

// afterClose runs f in its own goroutine once the session has closed.
func (r *AppendSession) afterClose(f func()) {
	r.closeHookMu.Lock()
	closed := r.closeSignalled
	if !closed {
		r.closeHook = f
	}
	r.closeHookMu.Unlock()
	if closed {
		go f()
	}
}

// Submit waits for capacity, accepts the batch, and returns its [Ticket].
// Batches are accepted, and appended, in the order of Submit calls,
// and capacity is granted in that order. Canceling ctx while Submit waits
// accepts nothing and returns an [AbortedError]. If the session is closing or
// closed, Submit fails with a [SessionClosedError]. Submit copies input when
// called, so later changes to it have no effect. Submit fails with a
// [ValidationError] if MatchSeqNum plus the number of records would exceed
// the largest uint64.
func (r *AppendSession) Submit(ctx context.Context, input *AppendInput) (*Ticket, error) {
	if r.pumpCtx.Err() != nil {
		r.startPump()
		<-r.pumpDone
		return nil, r.sessionClosedError()
	}
	if r.closing.Load() {
		return nil, r.sessionClosedError()
	}

	// Checked before copying, so an oversized batch is rejected without
	// being copied.
	if _, err := validateAppendInput(input); err != nil {
		return nil, r.op.fail(err, 0)
	}
	// Copied before the capacity wait, so the batch that is validated,
	// counted against capacity, and sent is the one passed in (spec C10).
	input = cloneAppendInput(input)
	size, err := validateAppendInput(input)
	if err != nil {
		return nil, r.op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A canceled submit accepts nothing, even when capacity is free (spec T8).
	if err := ctx.Err(); err != nil {
		return nil, r.op.fail(newAbortedSubmitError(err), 0)
	}

	return r.createSubmitFuture(input, size).Wait(ctx)
}

// submitAsync is Submit without waiting or copying: the batch takes its place
// in submit order now, and the returned future resolves once it is accepted.
// The session keeps input, so the caller must not change it.
func (r *AppendSession) submitAsync(input *AppendInput) (*submitFuture, error) {
	if r.pumpCtx.Err() != nil {
		r.startPump()
		<-r.pumpDone
		return nil, r.sessionClosedError()
	}
	if r.closing.Load() {
		return nil, r.sessionClosedError()
	}
	size, err := validateAppendInput(input)
	if err != nil {
		return nil, r.op.fail(err, 0)
	}
	return r.createSubmitFuture(input, size), nil
}

// sessionClosedError reports a call the closed session won't handle, with
// the session's failure so far (spec E6).
func (r *AppendSession) sessionClosedError() error {
	r.closedMu.RLock()
	defer r.closedMu.RUnlock()
	return r.op.fail(newSessionClosedError(r.failure), 0)
}

// failureSoFar returns the session's failure, or nil if it has none yet.
func (r *AppendSession) failureSoFar() error {
	r.closedMu.RLock()
	defer r.closedMu.RUnlock()
	return r.failure
}

func (r *AppendSession) createSubmitFuture(input *AppendInput, size int64) *submitFuture {
	ticketCh := make(chan *Ticket, 1)
	errCh := make(chan error, 1)
	waitCtx, cancelWait := context.WithCancel(r.pumpCtx)
	future := &submitFuture{ticketCh: ticketCh, errCh: errCh, cancelWait: cancelWait, op: r.op}

	// Capacity is granted, and batches are queued, in Submit order: each
	// submission waits for its predecessor to be queued or to fail.
	done := make(chan struct{})
	r.submitMu.Lock()
	prev := r.submitTail
	r.submitTail = done
	r.submitMu.Unlock()

	go func() {
		defer close(done)
		defer cancelWait()
		if prev != nil {
			select {
			case <-prev:
			case <-waitCtx.Done():
				// Withdrawn, or the session ended: drop the batch now rather
				// than holding it until the submissions ahead finish, but keep
				// this place in line so the next one still waits for them
				// (spec A4a). reserve then fails, since waitCtx is done.
				input = nil
				<-prev
			}
		}
		err := r.capacity.reserve(waitCtx, size)
		if err != nil && r.pumpCtx.Err() != nil {
			// The session was aborted or failed: wait for the pump to fail
			// the batches ahead of this one, so the session's failure is
			// recorded. A canceled Wait can still withdraw meanwhile.
			<-r.pumpDone
		}
		if !future.state.CompareAndSwap(submitPending, submitSettled) {
			// Withdrawn by a canceled Wait.
			if err == nil {
				r.capacity.release(size)
			}
			return
		}
		if err != nil && (isSessionClosed(err) || r.pumpCtx.Err() != nil) {
			// The session closed or was aborted while this batch waited:
			// report it with the session's failure (spec A4c).
			err = r.sessionClosedError()
		}
		if err != nil {
			errCh <- r.op.fail(err, 0)
			return
		}

		entry, err := r.enqueueReservedEntry(input, size)
		if err != nil {
			r.capacity.release(size)
			errCh <- err
			return
		}
		ticketCh <- &Ticket{ackCh: entry.resultCh, op: r.op}
	}()

	return future
}

// Flush waits until the server acknowledges every batch that Submit accepted
// before this call. It returns nil once they are all acknowledged, even if the
// session has since closed or failed. If any of them fails, Flush returns the
// session's failure. Canceling ctx ends only the wait and returns an
// [AbortedError].
func (r *AppendSession) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.inflightMu.RLock()
	last := r.lastEntry
	r.inflightMu.RUnlock()
	if last == nil {
		return nil
	}
	// Acks arrive in order, so once the last accepted batch is acknowledged,
	// every batch before it is too. An outcome that is already in wins over
	// a canceled ctx, as for Ack (spec A6, A7).
	select {
	case <-last.settled:
	default:
		select {
		case <-last.settled:
		case <-ctx.Done():
			return r.op.fail(newAbortedError(ctx.Err()), 0)
		}
	}
	if last.result.err == nil {
		return nil
	}
	r.closedMu.RLock()
	failure := r.failure
	r.closedMu.RUnlock()
	if failure != nil {
		return failure
	}
	return last.result.err
}

// Close rejects new submissions and waits until every batch the session
// accepted, including batches not yet sent, has an outcome. It returns the
// session's failure, if any. Every call returns the same result.
func (r *AppendSession) Close() error {
	r.closeOnce.Do(func() {
		// Transition to closing or closed atomically under inflightMu and
		// stateMu: with nothing pending the session is closed at once, never
		// closing, and enqueues check closing under inflightMu so none can
		// slip in after this check (spec A8a, A9).
		r.inflightMu.Lock()
		r.stateMu.Lock()
		if len(r.inflightQueue) == 0 {
			r.closedMu.Lock()
			r.closed = true
			r.closedMu.Unlock()
		}
		r.closing.Store(true)
		r.stateMu.Unlock()
		// A session that accepted nothing never started its pump.
		neverStarted := false
		r.pumpOnce.Do(func() { neverStarted = true })
		r.inflightMu.Unlock()
		r.capacity.Close()
		if neverStarted {
			r.signalCloseDone()
			if r.releaseClient != nil {
				r.releaseClient()
			}
			close(r.pumpDone)
		}
		r.wakeupPump()
		<-r.closeDone

		r.stateMu.Lock()
		r.closedMu.Lock()
		r.closed = true
		r.closedMu.Unlock()
		r.unackedBytes, r.unackedBatches = 0, 0
		r.stateMu.Unlock()

		r.pumpCancel()
		<-r.pumpDone

		// Fail any entries that raced into the queue between drain completion
		// and pump exit (Submit that passed the closing check just before Close).
		r.inflightMu.Lock()
		for _, entry := range r.inflightQueue {
			if atomic.CompareAndSwapInt32(&entry.completed, 0, 1) {
				entry.settle(&inflightResult{err: r.op.fail(newSessionClosedError(nil), 0)})
			}
			r.capacity.release(entry.meteredBytes)
		}
		r.inflightQueue = nil
		sessionsToClose := r.collectSessionRefsLocked()
		r.inflightMu.Unlock()

		r.sessionMu.RLock()
		current := r.currentSession
		r.sessionMu.RUnlock()

		if current != nil {
			sessionsToClose = append(sessionsToClose, current)
		}
		if len(sessionsToClose) > 0 {
			r.closeAllSessions(sessionsToClose)
		}

		r.readWG.Wait()
	})

	r.closedMu.RLock()
	defer r.closedMu.RUnlock()
	return r.failure
}

// Lifecycle status of an append session or Producer.
type AppendSessionStatus string

const (
	// Accepting new batches or records.
	AppendSessionStatusOpen AppendSessionStatus = "open"
	// Close was called, and accepted work is still settling.
	AppendSessionStatusClosing AppendSessionStatus = "closing"
	// Closed cleanly, or aborted with nothing pending.
	AppendSessionStatusClosed AppendSessionStatus = "closed"
	// Closed by a failure, or aborted with work pending.
	AppendSessionStatusFailed AppendSessionStatus = "failed"
)

// Snapshot of an [AppendSession], returned by [AppendSession.State]. Every
// field is from the same moment.
type AppendSessionState struct {
	// Lifecycle status.
	Status AppendSessionStatus
	// Error the session failed with, the same one Close returns. Set only
	// when Status is AppendSessionStatusFailed.
	Failure error
	// Metered bytes of accepted batches awaiting acknowledgement, counted
	// against MaxUnackedBytes. 0 once closed or failed.
	UnackedBytes uint64
	// Accepted batches awaiting acknowledgement. 0 once closed or failed.
	UnackedBatches uint64
	// Batches acknowledged so far.
	AckedBatches uint64
	// Most recent acknowledgement, or nil if there is none yet.
	LastAck *AppendAck
}

// State returns a snapshot of the session. It doesn't block, and it is safe to
// call from any goroutine.
func (r *AppendSession) State() AppendSessionState {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	state := AppendSessionState{
		Status:         AppendSessionStatusOpen,
		UnackedBytes:   r.unackedBytes,
		UnackedBatches: r.unackedBatches,
		AckedBatches:   r.ackedBatches,
	}
	if r.lastAckedPosition != nil {
		state.LastAck = new(*r.lastAckedPosition)
	}
	// Every write of closing, closed, and failure holds stateMu, together
	// with zeroing the unacked counts, so they are read here with them.
	switch {
	case r.closed && r.failure != nil:
		state.Status, state.Failure = AppendSessionStatusFailed, r.failure
	case r.closed:
		state.Status = AppendSessionStatusClosed
	case r.closing.Load():
		state.Status = AppendSessionStatusClosing
	}
	return state
}

// Adds a capacity-reserved entry to the inflight queue unless shutdown has already started.
// Serializing this with inflightMu prevents late enqueues from racing with the pump's empty-queue
// shutdown check and final Close cleanup.
func (r *AppendSession) enqueueReservedEntry(input *AppendInput, size int64) (*inflightEntry, error) {
	entry := &inflightEntry{
		input:          input,
		expectedCount:  len(input.Records),
		meteredBytes:   size,
		requestTimeout: r.streamClient.basinClient.requestTimeout,
		resultCh:       make(chan *inflightResult, 1),
		settled:        make(chan struct{}),
	}

	r.inflightMu.Lock()
	if r.pumpCtx.Err() != nil {
		// The session was aborted before the pump marked it closing: ensure
		// the pump runs and records any failure before reporting
		// SessionClosedError (spec A4c, A8c).
		r.startPump()
		r.inflightMu.Unlock()
		<-r.pumpDone
		return nil, r.sessionClosedError()
	}
	if r.closing.Load() {
		r.inflightMu.Unlock()
		return nil, r.sessionClosedError()
	}
	r.inflightQueue = append(r.inflightQueue, entry)
	r.lastEntry = entry
	r.stateMu.Lock()
	r.unackedBytes += uint64(size)
	r.unackedBatches++
	r.idleSince = time.Time{}
	r.stateMu.Unlock()
	// Started under inflightMu, which Close takes before deciding the pump
	// never started, so an accepted batch always has a pump (spec A8a).
	r.startPump()
	r.inflightMu.Unlock()

	r.wakeupPump()

	return entry, nil
}

// the main session loop that processes the inflight queue
func (r *AppendSession) runPump() {
	defer close(r.pumpDone)
	defer func() {
		if r.releaseClient != nil {
			r.releaseClient()
		}
	}()

	timer := time.NewTimer(time.Hour)
	stopAppendPumpTimer(timer)
	defer stopAppendPumpTimer(timer)

	for {
		timerCh := resetAppendPumpTimer(timer, r.nextPumpDeadline())

		select {
		case <-r.pumpCtx.Done():
			var err error = newSessionClosedError(nil)
			if r.parentCtx.Err() != nil {
				// An abort is not an attempt failure, so it counts no attempts.
				err = r.op.fail(newAbortedError(abortCause(r.parentCtx)), 0)
			}
			r.failAllInflight(err)
			return

		case <-r.wakeup:

		case <-timerCh:
		}

		r.processInflightQueue()
		r.checkTimeouts()
		r.closeIdleRequest()
		if r.shouldStopPump() {
			return
		}
	}
}

// closeIdleRequest ends the open request once nothing has been pending for
// appendIdleTimeout. The next batch opens a new one (spec A3).
func (r *AppendSession) closeIdleRequest() {
	r.stateMu.RLock()
	idleSince := r.idleSince
	r.stateMu.RUnlock()
	if idleSince.IsZero() || time.Since(idleSince) < appendIdleTimeout {
		return
	}
	// Only the pump sends batches, so none can start on the request between
	// this check and taking it out of use.
	r.inflightMu.RLock()
	if len(r.inflightQueue) > 0 {
		r.inflightMu.RUnlock()
		return
	}
	r.sessionMu.Lock()
	session := r.currentSession
	r.currentSession = nil
	if session != nil {
		session.claimed.Store(true)
	}
	r.sessionMu.Unlock()
	r.inflightMu.RUnlock()

	r.stateMu.Lock()
	r.idleSince = time.Time{}
	r.stateMu.Unlock()
	if session != nil {
		logDebug(r.streamClient.logger, "append session closing idle request",
			"stream", string(r.streamClient.name))
		session.Close()
	}
}

func (r *AppendSession) nextPumpDeadline() time.Time {
	r.stateMu.RLock()
	deadline := r.retryAt
	if !r.idleSince.IsZero() {
		if idleAt := r.idleSince.Add(appendIdleTimeout); deadline.IsZero() || idleAt.Before(deadline) {
			deadline = idleAt
		}
	}
	r.stateMu.RUnlock()

	if timeoutAt := r.headTimeoutDeadline(); !timeoutAt.IsZero() && (deadline.IsZero() || timeoutAt.Before(deadline)) {
		deadline = timeoutAt
	}
	return deadline
}

// responseBegan starts the ack timers of all pending batches once the current
// attempt's 200 response begins. Until then they wait on the request, which
// has its own timeout, not on their acks (spec T7b, T7c).
func (r *AppendSession) responseBegan(session *transportAppendSession) {
	now := time.Now()
	r.inflightMu.Lock()
	r.sessionMu.RLock()
	current := r.currentSession == session
	r.sessionMu.RUnlock()
	if !current {
		r.inflightMu.Unlock()
		return
	}
	for _, entry := range r.inflightQueue {
		entry.attemptStart = now
	}
	r.inflightMu.Unlock()
	r.wakeupPump()
}

// headTimeoutDeadline is when the oldest unacked batch times out, or zero.
func (r *AppendSession) headTimeoutDeadline() time.Time {
	r.inflightMu.RLock()
	defer r.inflightMu.RUnlock()
	if len(r.inflightQueue) == 0 {
		return time.Time{}
	}
	head := r.inflightQueue[0]
	if head.requestTimeout <= 0 || head.attemptStart.IsZero() {
		return time.Time{}
	}
	return head.attemptStart.Add(head.requestTimeout)
}

// ensureHeadAckTimer starts the ack timer for the oldest pending batch once
// session's 200 response has begun if it is not yet timed (spec T7c).
func (r *AppendSession) ensureHeadAckTimer(session *transportAppendSession) {
	if session.awaitingResponse.Load() {
		return
	}
	started := false
	r.inflightMu.Lock()
	r.sessionMu.RLock()
	current := r.currentSession == session && !session.claimed.Load()
	r.sessionMu.RUnlock()
	if current && len(r.inflightQueue) > 0 && r.inflightQueue[0].attemptStart.IsZero() {
		r.inflightQueue[0].attemptStart = time.Now()
		started = true
	}
	r.inflightMu.Unlock()
	if started {
		r.wakeupPump()
	}
}

func resetAppendPumpTimer(timer *time.Timer, deadline time.Time) <-chan time.Time {
	stopAppendPumpTimer(timer)
	if deadline.IsZero() {
		return nil
	}
	delay := time.Until(deadline)
	if delay < 0 {
		delay = 0
	}
	timer.Reset(delay)
	return timer.C
}

func stopAppendPumpTimer(timer *time.Timer) {
	if timer == nil || timer.Stop() {
		return
	}
	select {
	case <-timer.C:
	default:
	}
}

func (r *AppendSession) shouldStopPump() bool {
	if !r.closing.Load() {
		return false
	}

	r.inflightMu.RLock()
	empty := len(r.inflightQueue) == 0
	r.inflightMu.RUnlock()
	if !empty {
		return false
	}

	r.signalCloseDone()
	return true
}

func (r *AppendSession) signalCloseDone() {
	r.closeDoneOnce.Do(func() {
		close(r.closeDone)
		r.closeHookMu.Lock()
		r.closeSignalled = true
		hook := r.closeHook
		r.closeHookMu.Unlock()
		if hook != nil {
			go hook()
		}
	})
}

func (r *AppendSession) wakeupPump() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

func (r *AppendSession) processInflightQueue() {
	select {
	case <-r.pumpCtx.Done():
		return
	default:
	}

	// Check-and-clear retryAt atomically under a single exclusive lock. A
	// separate read/clear sequence leaves a gap in which a concurrent
	// scheduleRetry (driven by the readAcks goroutine) can set retryAt only
	// to have it immediately overwritten here, bypassing the backoff delay.
	r.stateMu.Lock()
	if retryAt := r.retryAt; !retryAt.IsZero() {
		if time.Now().Before(retryAt) {
			r.stateMu.Unlock()
			return
		}
		r.retryAt = time.Time{}
	}
	r.stateMu.Unlock()

	r.inflightMu.RLock()
	queueLen := len(r.inflightQueue)
	r.inflightMu.RUnlock()

	if queueLen == 0 {
		return
	}

	logDebug(r.streamClient.logger, "append pump processing inflight",
		"stream", string(r.streamClient.name),
		"queue_len", queueLen)

	if err := r.getSession(); err != nil {
		var s2Err *ServerError
		if errors.As(err, &s2Err) && s2Err.IsRetryable() {
			logDebug(r.streamClient.logger, "append pump transport start failed, will retry",
				"stream", string(r.streamClient.name),
				"error", err)
			r.handleSessionStartError(err)
		} else {
			logDebug(r.streamClient.logger, "append pump transport start failed fatally",
				"stream", string(r.streamClient.name),
				"error", err)
			r.failAllInflight(err)
		}
		return
	}

	r.submitInflightBatches()
}

func (r *AppendSession) handleSessionStartError(err error) {
	maxAttempts := r.streamClient.retry().attempts()
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	r.stateMu.Lock()
	if r.currentAttempt >= maxAttempts-1 {
		r.stateMu.Unlock()
		logDebug(r.streamClient.logger, "append session max attempts exhausted after transport start failure",
			"stream", string(r.streamClient.name),
			"attempts", maxAttempts)
		r.failAllInflight(err)
		return
	}
	r.currentAttempt++
	attempt := r.currentAttempt
	r.stateMu.Unlock()

	r.scheduleRetry(attempt, err)
}

func (r *AppendSession) getSession() error {
	r.sessionMu.RLock()
	if r.currentSession != nil {
		r.sessionMu.RUnlock()
		return nil
	}
	r.sessionMu.RUnlock()

	r.sessionMu.Lock()
	defer r.sessionMu.Unlock()

	if r.currentSession != nil {
		return nil
	}
	// Until a claimed failure is resolved it may still fail the inflight
	// appends, so reconnecting could resend them; the resolution wakes the
	// pump. Checked under sessionMu, where failures are claimed.
	if r.failuresPending.Load() > 0 || r.pumpCtx.Err() != nil {
		return nil
	}

	logDebug(r.streamClient.logger, "append pump opening transport session",
		"stream", string(r.streamClient.name))

	r.stateMu.RLock()
	attempt := r.currentAttempt + 1
	r.stateMu.RUnlock()
	session, err := r.streamClient.createAppendSession(withAttempt(r.pumpCtx, attempt), r.responseBegan)
	if err != nil {
		logDebug(r.streamClient.logger, "append pump failed to open transport session",
			"stream", string(r.streamClient.name),
			"error", err)
		return err
	}

	r.currentSession = session
	r.readWG.Add(1)
	go func() {
		defer r.readWG.Done()
		r.readAcks(session)
	}()

	logDebug(r.streamClient.logger, "append pump transport session ready",
		"stream", string(r.streamClient.name))

	return nil
}

func (r *AppendSession) submitInflightBatches() {
	r.sessionMu.RLock()
	session := r.currentSession
	r.sessionMu.RUnlock()

	if session == nil {
		return
	}

	r.inflightMu.Lock()
	entries := make([]*inflightEntry, len(r.inflightQueue))
	copy(entries, r.inflightQueue)
	r.inflightMu.Unlock()

	for _, entry := range entries {
		if session.sendStopped.Load() {
			r.ensureHeadAckTimer(session)
			return
		}
		if session.holdInputsForReconnect() {
			return
		}

		r.inflightMu.RLock()
		skip := atomic.LoadInt32(&entry.completed) != 0 || entry.wasSentOnSessionLocked(session)
		r.inflightMu.RUnlock()
		if skip {
			continue
		}

		frame, err := session.marshalInput(entry.input)
		if err != nil {
			r.handleSessionError(session, err)
			return
		}

		r.inflightMu.Lock()
		if atomic.LoadInt32(&entry.completed) != 0 || entry.wasSentOnSessionLocked(session) {
			r.inflightMu.Unlock()
			continue
		}
		// A claimed request has failed; its failure is marked on batches
		// under inflightMu, so a batch recorded after the claim would miss
		// it. Remaining batches go on the next request.
		if session.claimed.Load() {
			r.inflightMu.Unlock()
			return
		}
		// Reserve the writer under inflightMu (same inflightMu -> session.mu
		// lock order as handleAck). For mock writers, sentOnSessions is
		// recorded here; for real appendRequestBody writers, onRead records it
		// under inflightMu right before Read copies bytes to net/http, waiting
		// on adviceGate if reconnect advice is pending (spec Terms, T6a, T10).
		writer, err := session.beginWrite()
		if err != nil {
			r.inflightMu.Unlock()
			if errors.Is(err, errAppendHalfClosed) {
				// Reconnect advice arrived; remaining entries go on the next request.
				return
			}
			session.failSend(err)
			return
		}
		if entry.attemptStart.IsZero() && !session.awaitingResponse.Load() {
			entry.attemptStart = time.Now()
		}
		reqBody, isRequestBody := writer.(*appendRequestBody)
		if !isRequestBody {
			entry.sentOnSessions = append(entry.sentOnSessions, session)
			r.sessionRefs[session]++
			session.markWriteSignalled()
		}
		r.inflightMu.Unlock()

		var onRead func() error
		if isRequestBody {
			entry := entry
			onRead = func() error {
				for {
					if gate := session.reconnectAdviceGate(); gate != nil {
						select {
						case <-gate:
							continue
						case <-reqBody.closed:
							return reqBody.getCloseErr()
						case <-r.pumpCtx.Done():
							return errAppendRequestClosed
						}
					}
					r.inflightMu.Lock()
					if session.claimed.Load() || session.isClosed() || session.reqCanceled() || session.terminalError() != nil || reqBody.isClosed() || r.pumpCtx.Err() != nil {
						r.inflightMu.Unlock()
						return errAppendRequestClosed
					}
					r.closedMu.RLock()
					closed := r.closed
					r.closedMu.RUnlock()
					if closed {
						r.inflightMu.Unlock()
						return errAppendRequestClosed
					}
					if session.isHalfClosed() {
						r.inflightMu.Unlock()
						return errAppendHalfClosed
					}
					if session.reconnectAdviceGate() != nil {
						// Advice arrived before we acquired inflightMu: wait for the decision.
						r.inflightMu.Unlock()
						continue
					}
					if atomic.LoadInt32(&entry.completed) != 0 || entry.wasSentOnSessionLocked(session) {
						r.inflightMu.Unlock()
						return errAppendRequestClosed
					}
					entry.sentOnSessions = append(entry.sentOnSessions, session)
					r.sessionRefs[session]++
					startedTimer := false
					if entry.attemptStart.IsZero() && !session.awaitingResponse.Load() {
						entry.attemptStart = time.Now()
						startedTimer = true
					}
					session.markWriteSignalled()
					r.inflightMu.Unlock()
					if startedTimer {
						r.wakeupPump()
					}
					return nil
				}
			}
		}

		stopWatch := r.watchTimeouts()
		err = session.writeFrame(writer, frame, onRead)
		stopWatch()
		if err != nil {
			if errors.Is(err, errAppendHalfClosed) {
				// Reconnect advice arrived before any byte was read; remaining
				// entries go on the next request.
				return
			}
			// The server may have ended the response, which closes the
			// request. Its acks and final error come first (spec T10), so
			// the reader ends the attempt, not this write.
			session.failSend(err)
			return
		}
	}
}

func (r *AppendSession) readAcks(session *transportAppendSession) {
	// Both channels are closed when the response ends, and select picks a
	// ready case at random, so either one can win. Handle the end from a
	// single exit point rather than from whichever branch observes it.
	endedCleanly := false
	reconnectAccepted := false
	defer func() {
		// A clean end is a lost connection unless nothing is left unacked
		// or queued, which handleClaimedSessionError treats as idle.
		if endedCleanly {
			r.handleSessionError(session, makeConnectionLostError(nil, "append session: response ended before all appends were acknowledged"))
		}
	}()
	handedOver := false
	processAck := func(ack *AppendAck) bool {
		ackAdvised := false
		if session.ackAdvisedCh != nil {
			ackAdvised = <-session.ackAdvisedCh
		}
		entry, sessionsToClose, ok := r.handleAck(session, ack)
		if !ok {
			return true
		}
		if session.ackAdvisedCh == nil {
			ackAdvised = session.holdInputsForReconnect()
		}
		// Decide reconnect advice and half-close the request before settling
		// the batch's ticket, so any batch submitted on observing the ack
		// cannot start on the advised request (spec T6a). Advice declined
		// during the cooldown is considered again each time it is repeated.
		if !reconnectAccepted && ackAdvised {
			if r.acceptReconnectAdvice() {
				reconnectAccepted = true
				session.halfClose()
			} else {
				session.declineReconnect()
			}
		}
		if entry != nil {
			entry.settle(&inflightResult{ack: ack})
		}
		r.closeStaleSessions(sessionsToClose)
		// Hand over once everything sent is acknowledged, without waiting
		// for the server to end the response, which it may not do promptly.
		if reconnectAccepted && !handedOver && !r.hasUnackedOnSession(session) {
			handedOver = true
			r.handOverOnAdvice(session)
			return true
		}
		r.wakeupPump()
		return false
	}
	acksCh := session.acksCh
	drainAcks := func() bool {
		for {
			select {
			case ack, ok := <-acksCh:
				if !ok {
					return false
				}
				if processAck(ack) {
					return true
				}
			default:
				return false
			}
		}
	}
	for {
		select {
		case ack, ok := <-acksCh:
			if !ok {
				// errorsCh closes first and may still contain a terminal
				// error. Consume it before deciding this was a clean end.
				acksCh = nil
				continue
			}
			if processAck(ack) {
				return
			}
			if session.reading.Load() && session.sendStopped.Load() {
				r.ensureHeadAckTimer(session)
			}

		case err := <-session.sendFailedCh():
			if session.reading.Load() {
				// The response says how the request ended (spec A3, T9).
				// The T7c ack timer bounds waiting on a hung response once
				// a pending batch is at the head of the queue.
				r.ensureHeadAckTimer(session)
				continue
			}
			if drainAcks() {
				return
			}
			r.handleSessionError(session, err)
			return

		case <-session.ackTimeoutCh():
			if drainAcks() {
				return
			}
			if r.endOnAckTimeout(session) {
				return
			}
			if session.reading.Load() && session.sendStopped.Load() {
				r.ensureHeadAckTimer(session)
			}

		case err, ok := <-session.errorsCh:
			if !ok {
				// errorsCh closes before acksCh, so drain any remaining
				// ACKs before treating the response as complete.
				for ack := range session.acksCh {
					if processAck(ack) {
						return
					}
				}
				endedCleanly = true
				return
			}
			// The transport publishes ACKs before reporting an error, but
			// select can deliver the error first. Complete those appends
			// before deciding which remaining entries to retry or fail.
			// Do not wait for closure: connection failures can report an
			// error without starting the reader that closes the channels.
			if drainAcks() {
				return
			}
			r.handleSessionError(session, err)
			return

		case <-r.pumpCtx.Done():
			return
		}
	}
}

func (r *AppendSession) acceptReconnectAdvice() bool {
	now := time.Now()
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if !r.advisedReconnects.shouldReconnect(now) {
		return false
	}
	r.advisedReconnects.record(now)
	return true
}

func (r *AppendSession) handleAck(session *transportAppendSession, ack *AppendAck) (*inflightEntry, []*transportAppendSession, bool) {
	r.inflightMu.Lock()

	// An ended attempt ignores anything received (spec T10). Its unacked
	// batches were already resent or failed.
	if session.claimed.Load() {
		r.inflightMu.Unlock()
		return nil, nil, false
	}

	if len(r.inflightQueue) == 0 {
		session.claimed.Store(true)
		r.inflightMu.Unlock()
		err := makeProtocolError(
			errors.New("received append ack with no unacked batch in flight"),
			appendSessionAckContext,
		)
		logDebug(r.streamClient.logger, "append session unexpected ack",
			"stream", string(r.streamClient.name),
			"error", err)
		r.failAllInflight(err)
		return nil, nil, false
	}

	entry := r.inflightQueue[0]

	if !entry.wasSentOnSessionLocked(session) {
		session.claimed.Store(true)
		r.inflightMu.Unlock()
		err := makeProtocolError(
			errors.New("received append ack for batch not sent on this session"),
			appendSessionAckContext,
		)
		logDebug(r.streamClient.logger, "append session unexpected ack",
			"stream", string(r.streamClient.name),
			"error", err)
		r.failAllInflight(err)
		return nil, nil, false
	}

	if err := r.validateAckLocked(entry, ack); err != nil {
		session.claimed.Store(true)
		r.inflightMu.Unlock()
		logDebug(r.streamClient.logger, "append session ack invariant violated",
			"stream", string(r.streamClient.name),
			"error", err)
		r.failAllInflight(err)
		return nil, nil, false
	}

	if !atomic.CompareAndSwapInt32(&entry.completed, 0, 1) {
		r.inflightMu.Unlock()
		return nil, nil, true
	}

	session.markAckReceived()

	r.inflightQueue[0] = nil
	r.inflightQueue = r.inflightQueue[1:]
	if len(r.inflightQueue) > 0 && !r.inflightQueue[0].attemptStart.IsZero() {
		// Spec T7c: timeout for the next oldest unacked batch starts when it becomes the head.
		r.inflightQueue[0].attemptStart = time.Now()
	}
	sessionsToClose := r.releaseEntrySessionsLocked(entry)

	r.stateMu.Lock()
	r.lastAckedPosition = ack
	r.currentAttempt = 0
	r.unackedBytes -= uint64(entry.meteredBytes)
	r.unackedBatches--
	r.ackedBatches++
	if len(r.inflightQueue) == 0 {
		r.idleSince = time.Now()
		if r.closing.Load() {
			// The final ack of a closing session closes it, before the
			// batch's ticket settles.
			r.closedMu.Lock()
			r.closed = true
			r.closedMu.Unlock()
		}
	}
	r.stateMu.Unlock()
	r.inflightMu.Unlock()

	r.capacity.release(entry.meteredBytes)

	return entry, sessionsToClose, true
}

func (r *AppendSession) validateAckLocked(entry *inflightEntry, ack *AppendAck) error {
	if ack == nil {
		return makeProtocolError(errors.New("append ack invariant violated: received nil ack"), appendSessionAckContext)
	}

	r.stateMu.RLock()
	last := r.lastAckedPosition
	r.stateMu.RUnlock()
	if err := checkAppendAck(ack, entry.expectedCount, entry.input.MatchSeqNum, last); err != nil {
		return makeProtocolError(err, appendSessionAckContext)
	}
	return nil
}

// handOverOnAdvice moves to a new request without consuming the retry budget.
func (r *AppendSession) handOverOnAdvice(session *transportAppendSession) {
	r.closedMu.RLock()
	closed := r.closed
	r.closedMu.RUnlock()
	if closed {
		// A final ack can close a closing session; the pump still has to
		// notice so Close can finish.
		r.wakeupPump()
		return
	}

	// Acquire inflightMu before sessionMu (matching responseBegan,
	// closeIdleRequest, handleSessionError, and endOnAckTimeout) so clearing
	// stale attemptStart timestamps is atomic with releasing currentSession and
	// cannot race a newly opened session (spec T6a, T7c).
	r.inflightMu.Lock()
	r.sessionMu.Lock()
	if r.currentSession != session {
		r.sessionMu.Unlock()
		r.inflightMu.Unlock()
		// An earlier handover may have found the request still referenced
		// by an entry the pump then unmarked.
		r.closeSessionIfUnused(session)
		return
	}
	r.currentSession = nil
	session.claimed.Store(true)
	for _, entry := range r.inflightQueue {
		entry.attemptStart = time.Time{}
	}
	r.sessionMu.Unlock()
	r.inflightMu.Unlock()
	// The advised connection was already poisoned when the advice was first
	// decoded, so reconnecting dials a fresh one.
	r.closeSessionIfUnused(session)

	logDebug(r.streamClient.logger, "append session reconnecting on server advice",
		"stream", string(r.streamClient.name))

	r.wakeupPump()
}

// endedIdle reports whether an attempt made progress and has no batch of its
// own still in flight (spec T9).
func (r *AppendSession) endedIdle(session *transportAppendSession) bool {
	return session != nil && session.ackReceived.Load() && !r.hasUnackedOnSession(session)
}

func (r *AppendSession) hasUnackedOnSession(session *transportAppendSession) bool {
	r.inflightMu.RLock()
	defer r.inflightMu.RUnlock()

	for _, entry := range r.inflightQueue {
		if atomic.LoadInt32(&entry.completed) != 0 {
			continue
		}
		if entry.wasSentOnSessionLocked(session) {
			return true
		}
	}
	return false
}

func (r *AppendSession) handleSessionError(failedSession *transportAppendSession, err error) {
	r.closedMu.RLock()
	closed := r.closed
	r.closedMu.RUnlock()
	if closed {
		return
	}

	// Atomically claim ownership of the failed session. The reader and the
	// timeout check can both end the same request; whichever swaps
	// currentSession from failedSession to nil wins, and the loser bails, so
	// a failure counts one attempt and schedules one retry.
	if failedSession == nil {
		return
	}
	// Hold inflightMu.RLock before sessionMu.Lock (same order as endOnAckTimeout
	// and closeIdleRequest) so setting claimed is atomic with onRead marking a
	// batch sent (spec T10).
	r.inflightMu.RLock()
	r.sessionMu.Lock()
	claimed := r.currentSession == failedSession
	if claimed {
		r.currentSession = nil
		failedSession.claimed.Store(true)
		if isNoSideEffectsError(err) && !isAbortedOrSessionClosed(err) {
			// A definite non-abort rejection settles this attempt atomically
			// with claiming it, so a concurrent abort cannot classify its
			// already-rejected batches as indefinite (spec A6a).
			failedSession.settled.Store(true)
		}
		r.failuresPending.Add(1)
	}
	r.sessionMu.Unlock()
	r.inflightMu.RUnlock()
	if !claimed {
		r.closeSessionIfUnused(failedSession)
		return
	}
	// The attempt is over: reset its request and stop reading it (spec T10).
	failedSession.Close()

	r.handleClaimedSessionError(failedSession, err)
}

// handleClaimedSessionError retries or fails inflight appends after the caller
// has claimed failedSession by clearing currentSession and counting it in
// failuresPending.
func (r *AppendSession) handleClaimedSessionError(failedSession *transportAppendSession, err error) {
	settled := true
	defer func() {
		if settled {
			failedSession.settled.Store(true)
		}
		r.failuresPending.Add(-1)
		r.wakeupPump()
	}()

	// After an abort or a terminal failure, the pump fails every batch; a
	// transport error caused by the abort must not take its place. Leave the
	// request unsettled unless it had already ended with a definite non-abort
	// error (such as server_draining or 412), so aborted in-flight batches
	// remain indefinite while already-rejected ones stay definite (spec A6a, A8c).
	if r.pumpCtx.Err() != nil {
		if !isNoSideEffectsError(err) || isAbortedOrSessionClosed(err) {
			settled = false
		}
		return
	}
	// A request that ended cleanly before its batches were acked was lost
	// (spec T9).
	if errors.Is(err, errAppendRequestClosed) {
		err = makeConnectionLostError(nil, "append session: request ended")
	}
	// A lost connection with no batch in flight is definite (spec E3).
	if lost, ok := err.(*ConnectionLostError); ok && !r.hasUnackedOnSession(failedSession) {
		unsent := *lost
		unsent.unsent = true
		err = &unsent
	}

	var classified S2Error
	isClassified := errors.As(err, &classified)
	if !endsIdleAttemptWithError(err) && r.endedIdle(failedSession) {
		// Nothing sent on this request is unacked, so nothing failed; queued
		// batches go out on a new request (spec T9).
		r.resetInflightAttemptStarts()
		logDebug(r.streamClient.logger, "append session idle request ended",
			"stream", string(r.streamClient.name),
			"error", err)
		return
	}

	draining := isServerDraining(err)
	// A drain is a planned handover only if the request made progress;
	// otherwise it counts as a retry, so a server that keeps draining
	// exhausts the budget instead of being redialed forever.
	if draining && failedSession != nil && failedSession.ackReceived.Load() {
		r.resetInflightAttemptStarts()
		logDebug(r.streamClient.logger, "append session reconnecting while server drains",
			"stream", string(r.streamClient.name))
		return
	}

	logDebug(r.streamClient.logger, "append session transport error",
		"stream", string(r.streamClient.name),
		"error", err)

	// Every batch a draining server did not acknowledge was never processed,
	// and nothing was sent on a request that never connected.
	connectErr := isConnectError(err)
	if r.requiresNoSideEffectsRetries() && !draining && !connectErr {
		if !r.canRetryUnderNoSideEffects(failedSession, err) {
			logDebug(r.streamClient.logger, "append session cannot retry under noSideEffects policy",
				"stream", string(r.streamClient.name),
				"error", err)
			r.failAllInflight(err)
			return
		}
	}

	if isClassified && !classified.IsRetryable() {
		logDebug(r.streamClient.logger, "append session error not retryable",
			"stream", string(r.streamClient.name),
			"error", err)
		r.failAllInflight(err)
		return
	}

	maxAttempts := r.streamClient.retry().attempts()
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	r.stateMu.Lock()
	if r.currentAttempt >= maxAttempts-1 {
		r.stateMu.Unlock()
		logDebug(r.streamClient.logger, "append session max attempts exhausted",
			"stream", string(r.streamClient.name),
			"attempts", maxAttempts)
		r.failAllInflight(err)
		return
	}
	r.currentAttempt++
	attempt := r.currentAttempt
	r.stateMu.Unlock()

	if !connectErr {
		r.markInflightUncertainty(failedSession, err)
	}
	r.resetInflightAttemptStarts()

	r.scheduleRetry(attempt, err)
}

// markInflightUncertainty remembers, per entry, that an attempt which may have
// taken effect is being retried, so a later definite failure cannot be
// reported as side-effect free for those entries.
func (r *AppendSession) markInflightUncertainty(failedSession *transportAppendSession, err error) {
	if isNoSideEffectsError(err) {
		return
	}
	if failedSession != nil && !failedSession.effectSignalled() {
		return
	}
	r.inflightMu.Lock()
	for _, entry := range r.inflightQueue {
		if failedSession == nil || entry.wasSentOnSessionLocked(failedSession) {
			entry.priorUncertainty = true
		}
	}
	r.inflightMu.Unlock()
}

func (r *AppendSession) resetInflightAttemptStarts() {
	r.inflightMu.Lock()
	for _, entry := range r.inflightQueue {
		entry.attemptStart = time.Time{}
	}
	r.inflightMu.Unlock()
}

func (r *AppendSession) failAllInflight(err error) {
	r.stateMu.RLock()
	attempts := r.currentAttempt + 1
	r.stateMu.RUnlock()
	err = r.op.fail(err, attempts)
	r.inflightMu.Lock()
	queueLen := len(r.inflightQueue)
	r.inflightMu.Unlock()

	logDebug(r.streamClient.logger, "append session failing all inflight",
		"stream", string(r.streamClient.name),
		"queue_len", queueLen,
		"error", err)

	r.inflightMu.Lock()
	sessionsToClose := r.failAllInflightLocked(err)
	r.inflightMu.Unlock()

	r.sessionMu.RLock()
	current := r.currentSession
	r.sessionMu.RUnlock()
	if current != nil {
		sessionsToClose = append(sessionsToClose, current)
	}

	r.closeAllSessions(sessionsToClose)
}

func (r *AppendSession) failAllInflightLocked(err error) []*transportAppendSession {
	// With nothing pending, an abort or an error after Close was called
	// closes the session cleanly. Any other error is the session's failure,
	// even with nothing pending (spec A8).
	var failure error
	if len(r.inflightQueue) > 0 || (!r.closing.Load() && !isAbortedOrSessionClosed(err)) {
		failure = err
	}
	// Each pending batch gets the first matching outcome in spec A6a. A batch
	// may have been appended if an earlier attempt that sent it may have
	// taken effect, or if this attempt sent it and err is indefinite. Callers
	// mark an indefinite failed request settled only after this returns, and an
	// abort leaves indefinite requests unsettled, so sentOnUnsettledLocked means
	// sent in an attempt that may have taken effect.
	definite := isNoSideEffectsError(err)
	type settle struct {
		entry               *inflightEntry
		mayHaveBeenAppended bool
	}
	settles := make([]settle, 0, len(r.inflightQueue))
	for _, entry := range r.inflightQueue {
		if !atomic.CompareAndSwapInt32(&entry.completed, 0, 1) {
			continue
		}
		mayHaveBeenAppended := entry.priorUncertainty || (!definite && entry.sentOnUnsettledLocked())
		settles = append(settles, settle{
			entry:               entry,
			mayHaveBeenAppended: mayHaveBeenAppended,
		})
		if mayHaveBeenAppended {
			// Spec A8: wrapped if any batch may have been appended.
			failure = r.op.fail(withPriorUncertainty(err, true), attemptsOf(err))
		}
	}
	results := make([]error, len(settles))
	for i, s := range settles {
		switch {
		case s.mayHaveBeenAppended:
			results[i] = r.op.fail(withPriorUncertainty(err, true), attemptsOf(err))
		case i == 0 && definite:
			results[i] = r.op.fail(err, attemptsOf(err))
		default:
			// The failure inside already counts the attempts.
			results[i] = r.op.fail(newSessionClosedError(failure), 0)
		}
	}

	// Zero unacked counts and record the failure before reporting closing or
	// waking waiting Submit calls, so neither a new Submit nor a woken waiter
	// can observe SessionClosedError without the failure or stale A9 state
	// (spec E6, A8, A9). Only record failure on the transition to closed so a
	// late error or abort cannot alter a closed session. stateMu is held
	// throughout so State sees all of it or none of it.
	r.stateMu.Lock()
	r.unackedBytes, r.unackedBatches = 0, 0
	r.closedMu.Lock()
	firstClose := !r.closed
	if firstClose {
		r.closed = true
		if r.failure == nil {
			r.failure = failure
		}
	}
	r.closedMu.Unlock()
	r.closing.Store(true)
	r.stateMu.Unlock()
	if firstClose {
		r.capacity.Close()
	}

	for i, s := range settles {
		s.entry.settle(&inflightResult{err: results[i]})
	}
	for _, entry := range r.inflightQueue {
		r.capacity.release(entry.meteredBytes)
	}

	r.inflightQueue = nil
	sessionsToClose := r.collectSessionRefsLocked()
	r.signalCloseDone()
	r.pumpCancel()
	return sessionsToClose
}

func (r *AppendSession) isClosed() bool {
	r.closedMu.RLock()
	closed := r.closed
	r.closedMu.RUnlock()
	return closed
}

// scheduleRetry backs off before the next request, for at least the
// retry-after-ms delay when err carries one (spec T3).
func (r *AppendSession) scheduleRetry(attempt int, err error) {
	config := r.streamClient.retry()
	delay := retryDelay(config, attempt, err)

	logDebug(r.streamClient.logger, "append session scheduling retry",
		"stream", string(r.streamClient.name),
		"attempt", attempt,
		"delay", delay)
	// A closing session keeps retrying, so it keeps notifying; an aborted
	// or already-closed one doesn't (spec A8a, A8c).
	if r.pumpCtx.Err() == nil && !r.isClosed() {
		config.notifyRetry(r.streamClient.logger, r.op, attempt, max(config.attempts(), 1), delay, err)
	}
	if r.pumpCtx.Err() != nil {
		return
	}

	if delay > 0 {
		r.stateMu.Lock()
		if r.retryAt.IsZero() {
			r.retryAt = time.Now().Add(delay)
		}
		r.stateMu.Unlock()
	}
	r.wakeupPump()
}

// watchTimeouts checks timeouts from another goroutine until the returned
// function is called. A write blocks while the server reads nothing, and the
// pump cannot check timeouts until it returns (spec T7b, T7c).
func (r *AppendSession) watchTimeouts() func() {
	requestTimeout := r.streamClient.basinClient.requestTimeout
	if requestTimeout <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(time.Hour)
		defer timer.Stop()
		var checked time.Time
		for {
			// An ack can move the deadline while the write blocks. A deadline
			// set after now ends no sooner than now + requestTimeout, so
			// checking again by then never misses one.
			wait := requestTimeout
			deadline := r.headTimeoutDeadline()
			if !deadline.IsZero() && !deadline.Equal(checked) {
				wait = min(wait, time.Until(deadline))
			}
			stopAppendPumpTimer(timer)
			timer.Reset(wait)
			select {
			case <-done:
				return
			case <-timer.C:
				checked = deadline
				r.checkTimeouts()
			}
		}
	}()
	return func() { close(done) }
}

// checkTimeouts tells the current request's reader when the oldest batch's
// ack timer has expired. The reader ends the request, so every ack it
// received is applied first (spec T10).
func (r *AppendSession) checkTimeouts() {
	select {
	case <-r.pumpCtx.Done():
		return
	default:
	}

	r.closedMu.RLock()
	closed := r.closed
	r.closedMu.RUnlock()
	if closed {
		return
	}

	r.inflightMu.RLock()
	_, expired := r.headAckTimedOutLocked(time.Now())
	r.inflightMu.RUnlock()
	if !expired {
		return
	}
	r.sessionMu.RLock()
	session := r.currentSession
	r.sessionMu.RUnlock()
	if session != nil {
		session.signalAckTimeout()
	}
}

// headAckTimedOutLocked reports whether the oldest batch's ack timer has
// expired, and when it started. Caller must hold inflightMu.
func (r *AppendSession) headAckTimedOutLocked(now time.Time) (time.Time, bool) {
	if len(r.inflightQueue) == 0 {
		return time.Time{}, false
	}
	head := r.inflightQueue[0]
	if head.requestTimeout <= 0 || head.attemptStart.IsZero() || now.Before(head.attemptStart.Add(head.requestTimeout)) {
		return time.Time{}, false
	}
	return head.attemptStart, true
}

// endOnAckTimeout ends session with a TimeoutError if the oldest batch's ack
// timer is still expired, and reports whether it did. Only the reader calls
// it, after applying the acks it received.
func (r *AppendSession) endOnAckTimeout(session *transportAppendSession) bool {
	// Check the head and claim the session under inflightMu, so the claim
	// sees every ack applied so far.
	now := time.Now()
	r.inflightMu.RLock()
	attemptStart, expired := r.headAckTimedOutLocked(now)
	if !expired {
		r.inflightMu.RUnlock()
		return false
	}
	r.sessionMu.Lock()
	if r.currentSession != session {
		r.sessionMu.Unlock()
		r.inflightMu.RUnlock()
		return false
	}
	r.currentSession = nil
	session.claimed.Store(true)
	r.failuresPending.Add(1)
	r.sessionMu.Unlock()
	r.inflightMu.RUnlock()

	// Retire the timed-out connection for new requests without disturbing
	// sibling streams (spec T7). The attempt is over even while batches still
	// reference it; closing it also unblocks a write stalled on it.
	session.poisonCapture.poison()
	session.Close()

	elapsed := now.Sub(attemptStart)
	logDebug(r.streamClient.logger, "append request timeout",
		"stream", string(r.streamClient.name),
		"elapsed", elapsed)

	r.handleClaimedSessionError(session, &TimeoutError{
		Message: fmt.Sprintf("append acknowledgement timed out after %v", elapsed),
	})
	return true
}

func (r *AppendSession) requiresNoSideEffectsRetries() bool {
	return r.streamClient.retry().AppendRetryPolicy.isNoSideEffects()
}

type inflightEntry struct {
	input          *AppendInput
	expectedCount  int
	meteredBytes   int64
	attemptStart   time.Time
	requestTimeout time.Duration
	resultCh       chan *inflightResult
	// settled is closed once result is set, so Flush can wait on the batch
	// without taking the result from its ticket.
	settled        chan struct{}
	result         *inflightResult
	completed      int32
	sentOnSessions []*transportAppendSession // tracks sessions this entry was sent on
	// priorUncertainty is set once an attempt carrying this entry failed in a
	// way that may have taken effect and was retried.
	priorUncertainty bool
}

// settle gives the batch its result. Callers settle each batch once.
// Publish to resultCh before closing settled so Flush never returns before
// the batch's ticket has settled (spec A7).
func (e *inflightEntry) settle(result *inflightResult) {
	e.result = result
	e.resultCh <- result
	close(e.resultCh)
	close(e.settled)
}

type inflightResult struct {
	ack *AppendAck
	err error
}

// endsIdleAttemptWithError reports whether err fails the session even when the
// attempt has nothing in flight: a protocol violation or a timeout (spec T9).
func endsIdleAttemptWithError(err error) bool {
	return errors.As(err, new(*ProtocolError)) || errors.As(err, new(*TimeoutError))
}

func isAbortedOrSessionClosed(err error) bool {
	return errors.As(err, new(*AbortedError)) || errors.As(err, new(*SessionClosedError))
}

func isNoSideEffectsError(err error) bool {
	var classified S2Error
	return errors.As(err, &classified) && classified.HasNoSideEffects()
}

func (r *AppendSession) canRetryUnderNoSideEffects(failedSession *transportAppendSession, err error) bool {
	if isNoSideEffectsError(err) {
		return true
	}
	if failedSession == nil {
		return false
	}
	return !failedSession.effectSignalled()
}

// sentOnUnsettledLocked reports whether entry was sent on a request whose
// failure, if any, has not been handled. Caller must hold inflightMu.
func (entry *inflightEntry) sentOnUnsettledLocked() bool {
	for _, session := range entry.sentOnSessions {
		if !session.settled.Load() {
			return true
		}
	}
	return false
}

// Caller must hold inflightMu.
func (entry *inflightEntry) wasSentOnSessionLocked(session *transportAppendSession) bool {
	for _, sent := range entry.sentOnSessions {
		if sent == session {
			return true
		}
	}
	return false
}

// Caller must hold inflightMu.
func (r *AppendSession) releaseEntrySessionsLocked(entry *inflightEntry) []*transportAppendSession {
	var sessionsToClose []*transportAppendSession
	for _, session := range entry.sentOnSessions {
		count, ok := r.sessionRefs[session]
		if !ok {
			continue
		}
		if count <= 1 {
			delete(r.sessionRefs, session)
			sessionsToClose = append(sessionsToClose, session)
		} else {
			r.sessionRefs[session] = count - 1
		}
	}
	entry.sentOnSessions = nil
	return sessionsToClose
}

func (r *AppendSession) collectSessionRefsLocked() []*transportAppendSession {
	sessions := make([]*transportAppendSession, 0, len(r.sessionRefs))
	for session := range r.sessionRefs {
		sessions = append(sessions, session)
	}
	r.sessionRefs = make(map[*transportAppendSession]int)
	return sessions
}

func (r *AppendSession) closeStaleSessions(sessions []*transportAppendSession) {
	if len(sessions) == 0 {
		return
	}
	r.sessionMu.RLock()
	current := r.currentSession
	r.sessionMu.RUnlock()
	for _, session := range sessions {
		if session == nil || session == current {
			continue
		}
		session.Close()
	}
}

func (r *AppendSession) closeAllSessions(sessions []*transportAppendSession) {
	if len(sessions) == 0 {
		return
	}
	for _, session := range sessions {
		if session == nil {
			continue
		}
		session.Close()
	}
}

func (r *AppendSession) closeSessionIfUnused(session *transportAppendSession) {
	if session == nil {
		return
	}
	r.inflightMu.Lock()
	count := r.sessionRefs[session]
	if count == 0 {
		delete(r.sessionRefs, session)
	}
	r.inflightMu.Unlock()
	if count == 0 {
		session.Close()
	}
}
