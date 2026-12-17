package s2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

var (
	errHeartbeatTimeout = errors.New("read session heartbeat timed out")
	// errReaderClosed is why Close cancels the session's context, which
	// tells it apart from an abort through the opening context.
	errReaderClosed = errors.New("read session closed")
)

// streamReader runs a read session on the goroutine that iterates it. It
// opens requests, reads and decodes frames, and retries only while iteration
// asks for the next record, so nothing is read ahead (spec R6b).
type streamReader struct {
	streamClient *StreamClient
	// op names the session in its errors (spec E7).
	op opScope
	// parentCtx is the context the session was opened with, bound to the
	// client; canceling it or closing the client aborts the session (spec R9d,
	// C12).
	parentCtx     context.Context
	releaseClient func()
	releaseOnce   sync.Once

	// ctx is canceled by Close (with cause errReaderClosed) or with parentCtx.
	ctx    context.Context
	cancel context.CancelCauseFunc

	baseOpts    *ReadOptions
	retryConfig *RetryConfig
	logger      *slog.Logger

	// The rest is owned by the iterating goroutine, except what stateMu
	// guards.
	attempt     *readAttempt
	attemptOpts *ReadOptions
	// attempts counts attempts in the current retry budget (spec T5a).
	attempts       int
	backoff        time.Duration
	batchesAtStart uint64
	recordsAtStart uint64
	batchesRead    uint64
	// closed mirrors ended for lock-free fast-path checks in IsOpen.
	closed atomic.Bool

	advisedReconnects advisedReconnects

	stateMu   sync.RWMutex
	ended     bool
	endErr    error
	stopAbort func() bool
	// lastTail and caughtUp are the R7 state that accessors read.
	lastTail *StreamPosition
	caughtUp bool
	// position is the read position after the last delivered record, or an
	// unclamped seq_num start before any.
	position *StreamPosition
	// lastTailAt starts the wait clock (spec R10d).
	lastTailAt time.Time
	// nextSeq and nextTS are the cursor after the last fetched record or
	// heartbeat, or an unclamped seq_num start, where a new request resumes.
	nextSeq     uint64
	nextTS      uint64
	hasNextSeq  bool
	recordsRead uint64
	bytesRead   uint64
}

// readAttempt is one request of a read session.
type readAttempt struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	stopClose func() bool
	body      io.ReadCloser
	frames    *internalframing.FrameReader
	capture   *poisonCapture
	opts      *ReadOptions
	// expired is set when the heartbeat timer fired as a frame arrived.
	expired bool
	// lastFrame is the latest frame read, checked for reconnect advice.
	lastFrame *internalframing.S2SFrame
}

func (a *readAttempt) close() {
	if a.stopClose != nil {
		a.stopClose()
	}
	// Close the body before canceling attemptCtx so net/http removes the
	// HTTP/2 stream before CloseIdleConnections runs on a retired connection
	// (spec C13c).
	_ = a.body.Close()
	a.cancel(nil)
}

// fetchedBatch is a received batch whose records iteration delivers.
type fetchedBatch struct {
	// records are the batch's records.
	records []SequencedRecord
	tail    *StreamPosition
	// end is the cursor after the whole batch.
	end StreamPosition
}

type fetchOutcome int

const (
	fetchedRecords fetchOutcome = iota
	// fetchedHeartbeat means a heartbeat arrived, leaving the session caught
	// up (spec R8, R6d).
	fetchedHeartbeat
	// fetchEnded means the session settled; endErr is its failure, if any.
	fetchEnded
)

func (s *StreamClient) newStreamReader(ctx context.Context, opts *ReadOptions, op opScope) (*streamReader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadOptions(opts); err != nil {
		return nil, err
	}

	retryCfg := s.retry()

	ctx, releaseClient, err := op.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	sessionCtx, cancel := context.WithCancelCause(ctx)

	r := &streamReader{
		streamClient:  s,
		op:            op,
		parentCtx:     ctx,
		releaseClient: releaseClient,
		ctx:           sessionCtx,
		cancel:        cancel,
		baseOpts:      cloneReadSessionOptions(opts),
		retryConfig:   retryCfg,
		logger:        s.basinClient.logger,
	}
	// An unclamped seq_num start is known before any message (spec R7a).
	// Its timestamp stays 0, so validation checks no timestamp until a
	// record or heartbeat arrives. Other starts stay unknown until the
	// server reports a position.
	if seqNum, ok := opts.startSeqNum(); ok && (opts.Clamp == nil || !*opts.Clamp) {
		r.nextSeq, r.hasNextSeq = seqNum, true
		r.position = &StreamPosition{SeqNum: seqNum}
	}
	// Settle immediately on abort (including while parked) and release the
	// client lifecycle hook when closed or aborted (spec R7d, R9d).
	r.stateMu.Lock()
	r.stopAbort = context.AfterFunc(r.parentCtx, r.abort)
	r.stateMu.Unlock()
	context.AfterFunc(sessionCtx, r.release)
	return r, nil
}

func (r *streamReader) release() {
	r.releaseOnce.Do(func() {
		r.stateMu.Lock()
		stopAbort := r.stopAbort
		r.stopAbort = nil
		r.stateMu.Unlock()
		if stopAbort != nil {
			stopAbort()
		}
		if r.releaseClient != nil {
			r.releaseClient()
		}
	})
}

func (r *streamReader) outcome() (bool, error) {
	r.stateMu.RLock()
	ended, err := r.ended, r.endErr
	r.stateMu.RUnlock()
	return ended, err
}

// settleCanceledLocked records a close or abort outcome if the session has not
// already settled. Caller must hold stateMu.
func (r *streamReader) settleCanceledLocked() {
	if r.ended {
		return
	}
	r.ended = true
	r.closed.Store(true)
	if errors.Is(context.Cause(r.ctx), errReaderClosed) {
		r.endErr = r.op.fail(newSessionClosedError(nil), 0)
	} else {
		r.endErr = r.op.fail(newAbortedError(abortCause(r.parentCtx)), 0)
	}
}

// abort settles the session on parentCtx cancel or client close, atomically
// with respect to consumer settling and state updates (spec R9, R9d).
func (r *streamReader) abort() {
	if r.parentCtx.Err() == nil {
		return
	}
	r.stateMu.Lock()
	if !r.ended {
		r.ended = true
		r.endErr = r.op.fail(newAbortedError(abortCause(r.parentCtx)), 0)
		r.closed.Store(true)
	}
	r.stateMu.Unlock()
	r.release()
}

// closeByCaller settles the session on Close, atomically with respect to
// consumer settling and state updates (spec R9, R9b).
func (r *streamReader) closeByCaller() {
	r.stateMu.Lock()
	if !r.ended {
		if r.parentCtx.Err() != nil {
			r.ended = true
			r.endErr = r.op.fail(newAbortedError(abortCause(r.parentCtx)), 0)
		} else {
			r.ended = true
			r.endErr = r.op.fail(newSessionClosedError(nil), 0)
		}
		r.closed.Store(true)
	}
	r.stateMu.Unlock()
	r.cancel(errReaderClosed)
	r.release()
}

// end settles the session with err, its failure, or nil for a clean end.
func (r *streamReader) end(err error) {
	r.stateMu.Lock()
	if !r.ended {
		if r.ctx.Err() != nil {
			r.settleCanceledLocked()
		} else {
			r.ended = true
			r.closed.Store(true)
			r.endErr = err
		}
	}
	r.stateMu.Unlock()
	r.closeAttempt()
	r.release()
}

// endCanceled settles a session that was closed (spec R9b) or aborted (spec
// R9d) before it ended on its own.
func (r *streamReader) endCanceled() {
	r.stateMu.Lock()
	r.settleCanceledLocked()
	r.stateMu.Unlock()
	r.closeAttempt()
	r.release()
}

func (r *streamReader) closeAttempt() {
	if r.attempt != nil {
		r.attempt.close()
		r.attempt = nil
	}
}

func (r *streamReader) maxAttempts() int {
	return max(r.retryConfig.attempts(), 1)
}

// attemptLimit is the retry budget for logs.
func (r *streamReader) attemptLimit(unbounded bool) any {
	if unbounded {
		return string(ReadRetryPolicyUnbounded)
	}
	return r.maxAttempts()
}

// settled reports whether the session has ended, settling a close or abort
// that iteration has not yet observed, and returns the session's outcome.
func (r *streamReader) settled() (bool, error) {
	if ended, err := r.outcome(); ended {
		r.closeAttempt()
		return true, err
	}
	if r.ctx.Err() != nil {
		r.endCanceled()
		return r.outcome()
	}
	return false, nil
}

// fetch pulls from the stream until it has records to deliver, the session
// ends, or, when stopOnHeartbeat is set, a heartbeat arrives.
func (r *streamReader) fetch(stopOnHeartbeat bool) (*fetchedBatch, fetchOutcome) {
	for {
		if ended, _ := r.outcome(); ended {
			r.closeAttempt()
			return nil, fetchEnded
		}
		if r.ctx.Err() != nil {
			r.endCanceled()
			return nil, fetchEnded
		}
		if r.attempt == nil {
			if r.limitsReached() {
				r.end(nil)
				return nil, fetchEnded
			}
			if r.backoff > 0 {
				if waitForRetryBackoff(r.ctx, r.backoff) != nil {
					continue
				}
				r.backoff = 0
			}
			if err := r.openAttempt(); err != nil {
				r.attemptEnded(err)
			}
			continue
		}

		batch, err := r.nextBatch()
		if err != nil || batch == nil {
			r.attemptEnded(err)
			continue
		}
		r.batchesRead++
		// Any received batch or heartbeat restores the retry budget (spec T5a).
		r.attempts = 0

		if len(batch.Records) == 0 {
			// A heartbeat (spec R7). Check close/abort atomically under stateMu
			// so R7 state never mutates after Close or abort (spec R7, R9).
			r.stateMu.Lock()
			if r.ended || r.ctx.Err() != nil {
				r.settleCanceledLocked()
				r.stateMu.Unlock()
				r.closeAttempt()
				r.release()
				return nil, fetchEnded
			}
			r.nextSeq, r.nextTS, r.hasNextSeq = batch.Tail.SeqNum, batch.Tail.Timestamp, true
			if r.lastTailAt.IsZero() {
				r.lastTailAt = time.Now()
			}
			tail := *batch.Tail
			r.lastTail = &tail
			r.position = &StreamPosition{SeqNum: tail.SeqNum, Timestamp: tail.Timestamp}
			r.caughtUp = true
			r.stateMu.Unlock()
			r.afterBatch()
			if stopOnHeartbeat {
				return nil, fetchedHeartbeat
			}
			continue
		}

		var meteredBytes uint64
		for _, record := range batch.Records {
			meteredBytes += record.MeteredBytes()
		}
		last := batch.Records[len(batch.Records)-1]
		r.advanceState(uint64(len(batch.Records)), meteredBytes, last)
		fetched := &fetchedBatch{
			tail: batch.Tail,
			end:  StreamPosition{SeqNum: last.SeqNum + 1, Timestamp: last.Timestamp},
		}
		fetched.records = batch.Records
		r.afterBatch()
		return fetched, fetchedRecords
	}
}

// afterBatch ends the attempt once count or bytes is exhausted (spec R10c), or
// hands over to a new request when the server advises it (spec T6a).
func (r *streamReader) afterBatch() {
	if r.attempt == nil {
		return
	}
	advised := r.attempt.reconnectAdvised()
	if advised {
		r.attempt.capture.poison()
	}
	if r.limitsReached() || r.attempt.expired {
		// expired: the heartbeat timer fired as this frame arrived, which
		// canceled the request; move to a new one without counting a failure.
		r.closeAttempt()
		return
	}
	if advised {
		if r.advisedReconnects.shouldReconnect(time.Now()) {
			r.advisedReconnects.record(time.Now())
			logDebug(r.logger, "s2 read session reconnecting on server advice",
				"stream", string(r.streamClient.name),
				"advised_reconnects", r.advisedReconnects.count)
			r.closeAttempt()
		}
	}
}

// deliver sets the state for handing record i of b to the caller (spec R7):
// the first record also takes the batch's tail, and when closeOnFinal is true
// on the final record, the clean close applies in the same atomic step as R7
// (spec R9, R10c). Returns false if the session was already closed or aborted.
func (r *streamReader) deliver(b *fetchedBatch, i int, closeOnFinal bool) bool {
	isLast := i == len(b.records)-1
	r.stateMu.Lock()
	if r.ended || r.ctx.Err() != nil {
		r.settleCanceledLocked()
		r.stateMu.Unlock()
		r.closeAttempt()
		r.release()
		return false
	}
	if isLast {
		if b.tail != nil {
			tail := *b.tail
			r.lastTail = &tail
		}
		end := b.end
		r.position = &end
		r.caughtUp = b.tail != nil && b.end.SeqNum == b.tail.SeqNum
		if closeOnFinal {
			r.ended = true
			r.closed.Store(true)
			r.endErr = nil
		}
	} else {
		rec := b.records[i]
		if i == 0 && b.tail != nil {
			tail := *b.tail
			r.lastTail = &tail
		}
		r.position = &StreamPosition{SeqNum: rec.SeqNum + 1, Timestamp: rec.Timestamp}
		r.caughtUp = b.tail != nil && rec.SeqNum+1 == b.tail.SeqNum
	}
	r.stateMu.Unlock()
	if isLast && closeOnFinal {
		r.closeAttempt()
		r.release()
	}
	return true
}

// attemptEnded handles the end of an attempt: err is nil for a clean end.
func (r *streamReader) attemptEnded(err error) {
	opts := r.attemptOpts
	r.closeAttempt()
	if r.closed.Load() || r.ctx.Err() != nil {
		return
	}
	if err == nil {
		// A resumed request that sent a reduced wait, fetched a record, and
		// ended while caught up with wait left continues on a new request
		// without backoff (spec R10d).
		if r.IsCaughtUp() && r.shouldContinueAfterReducedWait(opts, r.recordsRead > r.recordsAtStart) {
			if next := r.buildAttemptOptions(0); next != nil && next.Wait != nil && *next.Wait > 0 {
				// The new request waits the full wait.
				r.stateMu.Lock()
				r.lastTailAt = time.Now()
				r.stateMu.Unlock()
				r.attempts = 0
				return
			}
		}
		r.end(nil)
		return
	}

	progressed := r.batchesRead > r.batchesAtStart
	// A drain is a planned handover only if the request made progress;
	// otherwise it counts as a retry, so a server that keeps draining
	// exhausts the budget instead of being redialed forever (spec T6).
	if isServerDraining(err) && progressed {
		logDebug(r.logger, "s2 read session reconnecting while server drains", "stream", string(r.streamClient.name))
		return
	}
	// Once count or bytes is exhausted, a lost connection ends the session
	// cleanly instead of opening another request (spec R10c).
	if r.recordsRead > 0 && r.limitsReached() && isRetryableReadError(r.ctx, err) {
		r.end(nil)
		return
	}

	r.attempts++
	unbounded := r.baseOpts != nil && r.baseOpts.RetryPolicy == ReadRetryPolicyUnbounded
	if !isRetryableReadError(r.ctx, err) || (!unbounded && r.attempts >= r.maxAttempts()) {
		logDebug(r.logger, "s2 read session failed",
			"stream", string(r.streamClient.name),
			"consecutive_failures", r.attempts,
			"max_attempts", r.attemptLimit(unbounded),
			"error", err)
		r.end(r.op.fail(err, r.attempts))
		return
	}
	r.backoff = retryDelay(r.retryConfig, r.attempts, err)
	logDebug(r.logger, "s2 read session retrying",
		"stream", string(r.streamClient.name),
		"consecutive_failures", r.attempts,
		"max_attempts", r.attemptLimit(unbounded),
		"delay", r.backoff,
		"error", err)
	if !r.closed.Load() && r.ctx.Err() == nil {
		budget := r.maxAttempts()
		if unbounded {
			budget = 0
		}
		r.retryConfig.notifyRetry(r.logger, r.op, r.attempts, budget, r.backoff, err)
	}
}

// openAttempt sends a request and waits for its response to begin.
func (r *streamReader) openAttempt() error {
	opts := r.buildAttemptOptions(0)
	logDebug(r.logger, "s2 read session attempt", "stream", string(r.streamClient.name), "attempt", r.attempts+1)
	r.attemptOpts = opts
	r.batchesAtStart = r.batchesRead
	r.recordsAtStart = r.recordsRead

	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(r.streamClient.name)))
	if query := buildReadQueryParams(opts); query != "" {
		path += "?" + query
	}
	ctx, capture := capturePoisonHandle(withAttempt(r.ctx, r.attempts+1))
	attemptCtx, cancel := context.WithCancelCause(ctx)
	fail := func(err error) error {
		cancel(nil)
		return err
	}

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, r.streamClient.basinClient.baseURL+path, nil)
	if err != nil {
		return fail(newValidationError(fmt.Sprintf("cannot create request: %v", err)))
	}
	req.Header.Set("Authorization", "Bearer "+r.streamClient.basinClient.accessToken.reveal())
	req.Header.Set("Accept", "application/protobuf")
	req.Header.Set("Accept-Encoding", r.streamClient.basinClient.compression.AcceptEncoding())
	req.Header.Set("Content-Type", "s2s/proto")
	if basinName := r.streamClient.basinClient.basinHeaderValue(); basinName != "" {
		req.Header.Set("s2-basin", basinName)
	}
	setEncryptionKeyHeader(req.Header, r.streamClient.encryptionKey)
	if err := setStreamConfigHeader(req.Header, r.streamClient.streamConfig); err != nil {
		return fail(err)
	}

	// Spec T7b: bound the wait until a 2xx response begins, or until a non-2xx
	// body is read. The heartbeat timeout covers the 2xx body.
	requestTimeout := r.streamClient.basinClient.requestTimeout
	if requestTimeout <= 0 {
		requestTimeout = defaultRequestTimeout
	}
	connectionTimeout := r.streamClient.basinClient.connectionTimeout
	traceCtx, stopTimer := timeRequest(attemptCtx, cancel, requestTimeout, connectionTimeout)
	defer func() { _ = stopTimer() }()
	req = req.WithContext(traceCtx)
	// An error decoded in full before the timer fired is kept, and so is a
	// non-2xx response whose body the timer cut off (spec T7).
	timedOut := func(err error) error {
		return requestTimeoutError(traceCtx, err, "read session request", requestTimeout, connectionTimeout)
	}

	resp, err := r.streamClient.getHTTPClient().Do(req)
	if err != nil {
		if timeoutErr := timedOut(err); timeoutErr != nil {
			if shouldRetireConnection(timeoutErr) {
				capture.poison()
			}
			return fail(timeoutErr)
		}
		if r.ctx.Err() != nil {
			return fail(r.ctx.Err())
		}
		logDebug(r.logger, "s2 read session connect error", "stream", string(r.streamClient.name), "error", err)
		return fail(transportError(req.Context(), err, "read session"))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logDebug(r.logger, "s2 read session http status", "stream", string(r.streamClient.name), "status", resp.StatusCode)
		err := parseHTTPError(resp, r.streamClient.basinClient.compression)
		if shouldRetireConnection(err) || errors.Is(context.Cause(traceCtx), errRequestTimedOut) {
			capture.poison()
		}
		return fail(err)
	}
	// Any other 2xx isn't an s2s session (spec T9).
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fail(makeProtocolError(fmt.Errorf("expected status 200, got %d", resp.StatusCode), "read session"))
	}
	if err := checkSessionResponseEncoding(resp.Header, "read session"); err != nil {
		_ = resp.Body.Close()
		return fail(err)
	}
	if fired := stopTimer(); fired != nil {
		// A timeout expired as the response began.
		timeoutErr := timeoutError(traceCtx, fired, "read session request", requestTimeout, connectionTimeout)
		if shouldRetireConnection(timeoutErr) {
			capture.poison()
		}
		_ = resp.Body.Close()
		return fail(timeoutErr)
	}
	// Closing, aborting, or a heartbeat timeout cancels attemptCtx from
	// another goroutine; closing the body unblocks a pending read even on a
	// transport that ignores cancellation.
	stopClose := context.AfterFunc(attemptCtx, func() { _ = resp.Body.Close() })
	r.attempt = &readAttempt{
		ctx:       attemptCtx,
		cancel:    cancel,
		stopClose: stopClose,
		body:      resp.Body,
		frames:    internalframing.NewFrameReader(resp.Body),
		capture:   capture,
		opts:      opts,
	}
	return nil
}

// nextBatch reads the next valid batch on the current attempt. It returns a
// nil batch once the attempt ends: with a nil error for a clean end.
func (r *streamReader) nextBatch() (*ReadBatch, error) {
	a := r.attempt
	// Consume any already-buffered frame or end-of-stream before arming the
	// heartbeat timer (spec R6b, T7d). The heartbeat timeout counts only time
	// spent waiting on the network. A frame that finished reading is kept even
	// if the timer fired meanwhile, but the timer canceled the request, so the
	// session moves on to a new one.
	frame, buffered, err := a.frames.TryReadFrame()
	if !buffered {
		timer := time.AfterFunc(tailWatchdogTimeout, func() { a.cancel(errHeartbeatTimeout) })
		frame, err = a.frames.ReadFrame()
		a.expired = !timer.Stop() && err == nil
	} else {
		a.expired = false
	}
	a.lastFrame = frame

	if err != nil {
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		// The response ended, or sent a malformed frame. That came from the
		// server, so it counts even if the heartbeat timer fired as it
		// arrived: canceling the request never reads as either (spec T7d).
		// The server ends a response cleanly only on a stop condition, so
		// any other end means the connection was lost, as does a response
		// cut off mid-frame (spec T9).
		serverEnded := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		switch {
		case err == io.EOF && hasReadStopOption(a.opts):
			return nil, nil
		case errors.Is(err, internalframing.ErrMalformedFrame):
			return nil, makeProtocolError(err, "read session frame")
		case !serverEnded && errors.Is(context.Cause(a.ctx), errHeartbeatTimeout):
			a.capture.poison()
			return nil, &TimeoutError{Message: fmt.Sprintf("no batch received for %.0f seconds", tailWatchdogTimeout.Seconds())}
		}
		logDebug(r.logger, "s2 read session response ended", "stream", string(r.streamClient.name), "error", err)
		return nil, makeConnectionLostError(err, "read session")
	}

	if err := checkFrameCompression(frame, r.streamClient.basinClient.compression, "read session frame"); err != nil {
		return nil, err
	}
	body, err := frame.DecompressedBody()
	if err != nil {
		return nil, makeProtocolError(err, "read session frame decompression")
	}
	if frame.Terminal {
		if frame.StatusCode == nil || *frame.StatusCode < 300 || *frame.StatusCode > 599 {
			return nil, makeProtocolError(
				fmt.Errorf("terminal frame status out of range: %s", formatTerminalStatus(frame.StatusCode)),
				"read session terminal frame",
			)
		}
		logDebug(r.logger, "s2 read session terminal error", "stream", string(r.streamClient.name), "status", *frame.StatusCode)
		err := decodeAPIError(*frame.StatusCode, body)
		if shouldRetireConnection(err) {
			a.capture.poison()
		}
		return nil, err
	}

	batch, err := parseReadBatch(body)
	if err != nil {
		return nil, err
	}
	logDebug(r.logger, "s2 read session batch", "stream", string(r.streamClient.name), "records", len(batch.Records))
	if err := r.checkBatch(batch); err != nil {
		return nil, err
	}
	if batch.Tail != nil && len(batch.Records) > 0 {
		r.stateMu.Lock()
		if r.lastTailAt.IsZero() {
			r.lastTailAt = time.Now()
		}
		r.stateMu.Unlock()
	}
	return batch, nil
}

func (a *readAttempt) reconnectAdvised() bool {
	return a.lastFrame != nil && a.lastFrame.ReconnectAdvised
}

// ReadSession reads records from a stream as the caller iterates it, reading
// from the network only inside [ReadSession.Next],
// [ReadSession.UntilCaughtUp] and [ReadSession.Events]. Call those from one
// goroutine at a time. [ReadSession.Close] and canceling the opening context
// work from any goroutine.
type ReadSession struct {
	reader  *streamReader
	batch   *fetchedBatch
	index   int
	current SequencedRecord
	err     error
}

// Opens a streaming read session. It sends no request until you first read
// from it.
// Call Close when done consuming records. Canceling ctx aborts the session,
// so pass a context that lasts as long as the session. A Count or Bytes of 0
// fails with a [ValidationError].
func (s *StreamClient) ReadSession(ctx context.Context, opts *ReadOptions) (*ReadSession, error) {
	reader, err := s.openStreamReader(ctx, opts, "read_session")
	if err != nil {
		return nil, err
	}
	return &ReadSession{reader: reader}, nil
}

func (s *StreamClient) openStreamReader(ctx context.Context, opts *ReadOptions, operation string) (*streamReader, error) {
	op := streamOp(operation, BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return nil, op.fail(err, 0)
	}
	reader, err := s.newStreamReader(ctx, opts, op)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return reader, nil
}

type advanceResult int

const (
	// advancedItem means iteration has a record, or a batch in the batch
	// view, to return.
	advancedItem advanceResult = iota
	// advancedHeartbeat means a heartbeat arrived, and iteration asked to
	// stop on one.
	advancedHeartbeat
	advancedEnd
)

// advance moves iteration to the next record.
func (s *ReadSession) advance(stopOnHeartbeat bool) advanceResult {
	r := s.reader
	if ended, endErr := r.settled(); ended {
		// Closing or aborting discards records fetched but not delivered
		// (spec R9).
		s.batch = nil
		s.err = endErr
		return advancedEnd
	}
	if s.batch == nil {
		batch, outcome := r.fetch(stopOnHeartbeat)
		switch outcome {
		case fetchEnded:
			_, s.err = r.outcome()
			return advancedEnd
		case fetchedHeartbeat:
			return advancedHeartbeat
		}
		s.batch, s.index = batch, 0
	}

	i := s.index
	// A count or bytes stop settles atomically on its final record (spec R9, R10c).
	closeOnFinal := r.attempt == nil && r.limitsReached()
	if !r.deliver(s.batch, i, closeOnFinal) {
		s.batch = nil
		_, s.err = r.outcome()
		return advancedEnd
	}
	s.current = s.batch.records[i]
	s.batch.records[i] = SequencedRecord{} // release delivered records
	s.index++
	if s.index == len(s.batch.records) {
		s.batch = nil
	}
	return advancedItem
}

// Blocks until a record is available or the session ends. When it returns
// true, Record() yields the record. When it returns false, call Err().
func (s *ReadSession) Next() bool {
	if s == nil || s.reader == nil {
		return false
	}
	for {
		switch s.advance(false) {
		case advancedItem:
			return true
		case advancedEnd:
			return false
		}
	}
}

// UntilCaughtUp iterates the session's records until it is caught up with the
// stream's tail. It ends with no records if the session is already
// caught up. Ending, or breaking out of the loop, leaves the session open, so
// later calls to Next continue from the next record. If the session ends with
// an error while it isn't caught up, the loop yields that error and stops, and
// so does every later loop; Err returns it too. If a stop condition ends the
// session first, the loop stops with no error and IsCaughtUp stays false.
func (s *ReadSession) UntilCaughtUp() iter.Seq2[SequencedRecord, error] {
	return func(yield func(SequencedRecord, error) bool) {
		if s == nil || s.reader == nil {
			return
		}
		for !s.IsCaughtUp() {
			switch s.advance(true) {
			case advancedHeartbeat:
				return
			case advancedEnd:
				if s.err != nil {
					yield(SequencedRecord{}, s.err)
				}
				return
			}
			if !yield(s.current, nil) {
				return
			}
		}
	}
}

// A record, or a heartbeat, from [ReadSession.Events].
type ReadEvent struct {
	// The next record. Zero for a heartbeat.
	Record SequencedRecord
	// Set only for a heartbeat: the stream's tail when the server sent it.
	Heartbeat *StreamPosition
}

// Events iterates the session's records, along with the heartbeats the server
// sends while it has no new records. A heartbeat holds the stream's tail, and
// the session's state already reflects it when the heartbeat arrives. Use
// Events to follow a stream that may go quiet, for example to save NextSeqNum
// as a checkpoint. A session can also reach the tail without a heartbeat, so
// use IsCaughtUp to check whether it has.
//
// Events can be mixed with Next and UntilCaughtUp without skipping records.
// Breaking out of the loop leaves the session open. If the session ends with
// an error, the loop yields that error and stops, and so does every later
// loop; Err returns it too.
func (s *ReadSession) Events() iter.Seq2[ReadEvent, error] {
	return func(yield func(ReadEvent, error) bool) {
		if s == nil || s.reader == nil {
			return
		}
		for {
			var event ReadEvent
			switch s.advance(true) {
			case advancedItem:
				event.Record = s.current
			case advancedHeartbeat:
				event.Heartbeat = s.reader.lastObservedTail()
			case advancedEnd:
				if s.err != nil {
					yield(ReadEvent{}, s.err)
				}
				return
			}
			if !yield(event, nil) {
				return
			}
		}
	}
}

// Returns the record that the session last returned.
func (s *ReadSession) Record() SequencedRecord {
	return s.current
}

// Reports the error, if any, that ended the session.
func (s *ReadSession) Err() error {
	return s.err
}

// Stops the session. Unless it already ended on a stop condition or error,
// Next then returns false and Err returns a *SessionClosedError; records
// fetched but not yet returned are dropped. Safe to call from any goroutine.
// Close always returns nil.
func (s *ReadSession) Close() error {
	if s == nil || s.reader == nil {
		return nil
	}
	s.reader.closeByCaller()
	return nil
}

// IsOpen reports whether the session can still return records. It is false
// once the session ends on a stop condition or error, and as soon as Close is
// called, the opening context is canceled, or the client is closed, even while
// Next is waiting.
func (s *ReadSession) IsOpen() bool {
	if s == nil || s.reader == nil {
		return false
	}
	return s.reader.isOpen()
}

func (r *streamReader) isOpen() bool {
	if r.closed.Load() {
		return false
	}
	if r.ctx.Err() != nil {
		r.abort()
		return false
	}
	return true
}

// IsCaughtUp reports whether the latest message the session received showed
// it had read up to the stream's tail. Use [StreamClient.CheckTail] for the
// current tail.
func (s *ReadSession) IsCaughtUp() bool {
	if s == nil || s.reader == nil {
		return false
	}
	return s.reader.IsCaughtUp()
}

func (r *streamReader) IsCaughtUp() bool {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.caughtUp
}

// NextSeqNum returns the sequence number of the next record the session
// will return, and whether that number is known. Resuming from it reads
// every record the session has not yet returned. If the session started at a
// sequence number without Clamp, the number is known before any record
// arrives; otherwise the number is known once the server reports a position.
func (s *ReadSession) NextSeqNum() (uint64, bool) {
	if s == nil || s.reader == nil {
		return 0, false
	}
	return s.reader.nextSeqNum()
}

func (r *streamReader) nextSeqNum() (uint64, bool) {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	if r.position == nil {
		return 0, false
	}
	return r.position.SeqNum, true
}

// Returns the last observed tail position, if known.
func (s *ReadSession) LastObservedTail() *StreamPosition {
	if s == nil || s.reader == nil {
		return nil
	}
	return s.reader.lastObservedTail()
}

func (r *streamReader) lastObservedTail() *StreamPosition {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	if r.lastTail == nil {
		return nil
	}
	tail := *r.lastTail
	return &tail
}
