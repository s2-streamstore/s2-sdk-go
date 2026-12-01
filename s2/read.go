package s2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

const (
	tailWatchdogTimeout      = 20 * time.Second
	readSessionBatchesBuffer = 10
)

type ReadOptions struct {
	// Start from a sequence number.
	SeqNum *uint64 `json:"seq_num,omitempty"`
	// Start from a timestamp.
	Timestamp *uint64 `json:"timestamp,omitempty"`
	// Start from number of records before the next sequence number.
	TailOffset *int64 `json:"tail_offset,omitempty"`
	// Record count limit.
	// Non-streaming reads are capped by the default limit of 1000 records.
	Count *uint64 `json:"count,omitempty"`
	// Metered bytes limit.
	// Non-streaming reads are capped by the default limit of 1 MiB.
	Bytes *uint64 `json:"bytes,omitempty"`
	// Duration in seconds to wait for new records.
	// The default duration is 0 if there is a bound on `count`, `bytes`, or `until`, and otherwise infinite.
	// Non-streaming reads are always bounded on `count` and `bytes`, so you can achieve long poll semantics by specifying a non-zero duration up to 60 seconds.
	// In the context of an SSE or S2S streaming read, the duration will bound how much time can elapse between records throughout the lifetime of the session.
	Wait *int32 `json:"wait,omitempty"`
	// Exclusive timestamp to read until.
	Until *uint64 `json:"until,omitempty"`
	// Start reading from the tail if the requested position is beyond it.
	// Otherwise, a `416 Range Not Satisfiable` response is returned.
	Clamp *bool `json:"clamp,omitempty"`
	// Whether to filter out command records from read results.
	// Filtering is performed client-side.
	// Defaults to false.
	IgnoreCommandRecords bool `json:"-"`
	// Stream configuration to apply if the stream is created on read.
	// Unset fields inherit the basin's default stream configuration.
	// Ignored if the stream already exists.
	StreamConfig *StreamConfig `json:"-"`
}

func buildReadQueryParams(opts *ReadOptions) string {
	if opts == nil {
		return ""
	}
	params := url.Values{}
	if opts.SeqNum != nil {
		params.Set("seq_num", strconv.FormatUint(*opts.SeqNum, 10))
	}
	if opts.Timestamp != nil {
		params.Set("timestamp", strconv.FormatUint(*opts.Timestamp, 10))
	}
	if opts.TailOffset != nil {
		params.Set("tail_offset", strconv.FormatInt(*opts.TailOffset, 10))
	}
	if opts.Count != nil {
		params.Set("count", strconv.FormatUint(*opts.Count, 10))
	}
	if opts.Bytes != nil {
		params.Set("bytes", strconv.FormatUint(*opts.Bytes, 10))
	}
	if opts.Wait != nil {
		params.Set("wait", strconv.FormatInt(int64(*opts.Wait), 10))
	}
	if opts.Until != nil {
		params.Set("until", strconv.FormatUint(*opts.Until, 10))
	}
	if opts.Clamp != nil {
		params.Set("clamp", strconv.FormatBool(*opts.Clamp))
	}
	return params.Encode()
}

func validateReadOptions(opts *ReadOptions) error {
	if opts == nil {
		return nil
	}
	if opts.TailOffset != nil && *opts.TailOffset < 0 {
		return newValidationError("tail_offset must be non-negative")
	}
	if opts.Wait != nil && *opts.Wait < 0 {
		return newValidationError("wait must be non-negative")
	}
	return nil
}

func (s *StreamClient) Read(ctx context.Context, opts *ReadOptions) (*ReadBatch, error) {
	op := streamOp("read", BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadOptions(opts); err != nil {
		return nil, op.fail(err, 0)
	}

	queryParams := buildReadQueryParams(opts)
	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(s.name)))
	if len(queryParams) > 0 {
		path += "?" + queryParams
	}

	var streamConfig *StreamConfig
	ignoreCommandRecords := false
	if opts != nil {
		streamConfig = cloneStreamConfigPtr(opts.StreamConfig)
		ignoreCommandRecords = opts.IgnoreCommandRecords
	}

	client := s.basinClient.httpClient
	if opts != nil && opts.Wait != nil && *opts.Wait > 0 && client.Timeout > 0 {
		// A long poll may legitimately hold the response for up to wait.
		extended := *client
		extended.Timeout += time.Duration(*opts.Wait) * time.Second
		client = &extended
	}

	batch, err := withRetries(ctx, op, s.basinClient.retryConfig, s.logger, func(ctx context.Context) (*ReadBatch, error) {
		httpClient := &httpClient{
			client:      client,
			baseURL:     s.basinClient.baseURL,
			accessToken: s.basinClient.accessToken,
			logger:      s.logger,
			basinName:   s.basinClient.basinHeaderValue(),
			compression: s.basinClient.compression,
		}

		var pbBatch pb.ReadBatch
		if err := httpClient.requestProto(
			ctx,
			"GET",
			path,
			nil,
			&pbBatch,
			s.encryptionKey,
			streamConfig,
		); err != nil {
			return nil, err
		}

		return convertPbReadBatch(&pbBatch), nil
	})

	if err != nil {
		return nil, err
	}

	if ignoreCommandRecords {
		batch.filterCommandRecords()
	}

	return batch, nil
}

// errReconnectAdvised is a planned handover, not a failure.
var (
	errReconnectAdvised   = errors.New("reconnect advised")
	errReadRequestTimeout = errors.New("read session request timed out")
	// errReaderClosed is why Close cancels the session's context, which
	// tells it apart from an abort through the opening context.
	errReaderClosed = errors.New("read session closed")
)

type readDelivery struct {
	records      []SequencedRecord
	caughtUpTail *StreamPosition
	consumed     chan struct{}
	// next is the read position once the whole batch, including filtered
	// command records, is consumed.
	next *StreamPosition
}

type streamReader struct {
	streamClient *StreamClient
	// op names the session in its errors (spec E7).
	op opScope
	// parentCtx is the context the session was opened with, bound to the
	// client; canceling it or closing the client aborts the session (spec R9d,
	// C12).
	parentCtx context.Context
	// releaseClient stops watching the client once run returns.
	releaseClient func()

	recordsCh chan readDelivery
	errorCh   chan error
	caughtUp  caughtUpState
	// stoppedCleanly is set before recordsCh closes if the reader ended on a
	// stop condition rather than an error or cancellation.
	stoppedCleanly atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc

	baseOpts *ReadOptions

	stateMu    sync.RWMutex
	lastTail   *StreamPosition
	lastTailAt time.Time
	nextSeq    uint64
	nextTS     uint64
	hasNextSeq bool

	respBody    io.ReadCloser
	bodyMu      sync.Mutex
	recordsRead uint64
	batchesRead uint64
	bytesRead   uint64
	retryConfig *RetryConfig
	logger      *slog.Logger

	advisedReconnects advisedReconnects
}

func (s *StreamClient) newStreamReader(ctx context.Context, opts *ReadOptions) (*streamReader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadOptions(opts); err != nil {
		return nil, err
	}

	var retryCfg *RetryConfig
	if s.basinClient.retryConfig != nil {
		cfgCopy := *s.basinClient.retryConfig
		retryCfg = &cfgCopy
	} else if DefaultRetryConfig != nil {
		cfgCopy := *DefaultRetryConfig
		retryCfg = &cfgCopy
	}

	op := streamOp("read_session", BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	ctx, releaseClient, err := op.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	sessionCtx, sessionCancel := context.WithCancelCause(ctx)

	session := &streamReader{
		streamClient:  s,
		op:            op,
		parentCtx:     ctx,
		releaseClient: releaseClient,
		recordsCh:     make(chan readDelivery, readSessionBatchesBuffer),
		errorCh:       make(chan error, 1),
		ctx:           sessionCtx,
		cancel:        func() { sessionCancel(errReaderClosed) },
		baseOpts:      cloneReadSessionOptions(opts),
		retryConfig:   retryCfg,
		logger:        s.basinClient.logger,
	}

	go session.run()

	return session, nil
}

func (r *streamReader) run() {
	var terminalErr error
	canceled := false
	defer func() {
		if r.releaseClient != nil {
			r.releaseClient()
		}
	}()
	defer func() {
		// A session whose count or bytes limit was reached closed on its
		// final record, so a later abort has no effect (spec R10c).
		// Once closed, a later abort has no effect (spec R9).
		closed := errors.Is(context.Cause(r.ctx), errReaderClosed)
		if canceled && terminalErr == nil && !closed && !r.limitsReached() {
			if r.parentCtx.Err() != nil {
				terminalErr = r.op.fail(newAbortedError(abortCause(r.parentCtx)), 0)
			}
		}
		r.stoppedCleanly.Store(terminalErr == nil && !canceled)
		r.caughtUp.end(terminalErr)
		if terminalErr != nil {
			logDebug(r.logger, "s2 read session error forwarded", "stream", string(r.streamClient.name), "error", terminalErr)
			r.errorCh <- terminalErr
		}
		close(r.recordsCh)
		close(r.errorCh)
	}()

	logDebug(r.logger, "s2 read session start", "stream", string(r.streamClient.name))

	cfg := DefaultRetryConfig
	if r.retryConfig != nil {
		cfg = r.retryConfig
	}

	maxAttempts := cfg.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	opts := r.buildAttemptOptions(0)
	consecutiveFailures := 0

	for {
		if r.limitsReached() {
			logDebug(r.logger, "s2 read session limits reached")
			return
		}

		logDebug(r.logger, "s2 read session attempt", "stream", string(r.streamClient.name), "attempt", consecutiveFailures+1)

		batchesBefore := r.batchesRead
		recordsBefore := r.recordsRead

		tailCtx, tailCancel := context.WithCancel(r.ctx)
		err := r.runOnce(withAttempt(tailCtx, consecutiveFailures+1), opts)
		tailCancel()

		if err == nil {
			// Spec R11c: if a resumed request sent a reduced wait, fetched at
			// least one record, has not exhausted count/bytes, and still has
			// remaining wait > 0, continue on a new request without backoff.
			if r.shouldContinueAfterReducedWait(opts, r.recordsRead > recordsBefore) {
				nextOpts := r.buildAttemptOptions(0)
				if nextOpts != nil && nextOpts.Wait != nil && *nextOpts.Wait > 0 {
					consecutiveFailures = 0
					opts = nextOpts
					continue
				}
			}
			return
		}
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			canceled = true
			return
		}

		// Any received batch or heartbeat resets the retry budget (spec T5a).
		progressed := r.batchesRead > batchesBefore
		if progressed {
			consecutiveFailures = 0
		}

		if errors.Is(err, errReconnectAdvised) {
			if r.limitsReached() {
				logDebug(r.logger, "s2 read session limits reached on server advice")
				return
			}
			// The advised connection's pooled entry was already poisoned when
			// the advice was decoded, so reconnecting dials afresh.
			r.caughtUp.setBehind()

			r.advisedReconnects.record(time.Now())
			logDebug(r.logger, "s2 read session reconnecting on server advice",
				"stream", string(r.streamClient.name),
				"advised_reconnects", r.advisedReconnects.count)

			opts = r.buildAttemptOptions(0)
			continue
		}

		// A drain is a planned handover only if the request made progress;
		// otherwise it counts as a retry, so a server that keeps draining
		// exhausts the budget instead of being redialed forever (spec T6).
		// Drains do not consume the reconnect-advice rate-limit bucket (spec T6a).
		if isServerDraining(err) && progressed {
			if r.limitsReached() {
				return
			}
			r.caughtUp.setBehind()
			logDebug(r.logger, "s2 read session reconnecting while server drains",
				"stream", string(r.streamClient.name))
			opts = r.buildAttemptOptions(0)
			continue
		}

		// Spec R11c: if count or bytes was already exhausted after fetching
		// records, close cleanly rather than opening another request.
		if r.recordsRead > 0 && r.limitsReached() && isRetryableReadError(r.ctx, err) {
			return
		}

		consecutiveFailures++

		if !isRetryableReadError(r.ctx, err) || consecutiveFailures >= maxAttempts {
			if r.ctx.Err() == nil {
				terminalErr = r.op.fail(err, consecutiveFailures)
				r.caughtUp.end(terminalErr)
				if consecutiveFailures >= maxAttempts {
					logDebug(r.logger, "s2 read session max attempts exhausted",
						"stream", string(r.streamClient.name),
						"attempts", consecutiveFailures,
						"error", err)
				} else {
					logDebug(r.logger, "s2 read session non-retryable error",
						"stream", string(r.streamClient.name),
						"error", err)
				}
			}
			canceled = terminalErr == nil
			return
		}

		// A new connection must report a tail before the session is caught up.
		r.caughtUp.setBehind()

		// consecutiveFailures is 1-based after the increment above (attempt 1 -> 2^0).
		delay := calculateRetryBackoff(cfg, consecutiveFailures)
		opts = r.buildAttemptOptions(delay)

		logDebug(r.logger, "s2 read session retrying",
			"stream", string(r.streamClient.name),
			"consecutive_failures", consecutiveFailures,
			"max_attempts", maxAttempts,
			"delay", delay,
			"error", err)

		if err := waitForRetryBackoff(r.ctx, delay); err != nil {
			canceled = true
			return
		}
	}
}

func (r *streamReader) Close() error {
	r.caughtUp.finish()
	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

func (r *streamReader) LastObservedTail() *StreamPosition {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	if r.lastTail == nil {
		return nil
	}
	copy := *r.lastTail
	return &copy
}

func (r *streamReader) closeRespBody() {
	r.bodyMu.Lock()
	body := r.respBody
	r.respBody = nil
	r.bodyMu.Unlock()
	if body != nil {
		body.Close()
	}
}

func (r *streamReader) buildAttemptOptions(plannedDelay time.Duration) *ReadOptions {
	r.stateMu.RLock()
	hasNextSeq := r.hasNextSeq
	nextSeq := r.nextSeq
	recordsRead := r.recordsRead
	bytesRead := r.bytesRead
	lastTailAt := r.lastTailAt
	r.stateMu.RUnlock()

	var opts *ReadOptions
	if r.baseOpts != nil {
		opts = cloneReadSessionOptions(r.baseOpts)
	} else if hasNextSeq {
		opts = &ReadOptions{}
	} else {
		return nil
	}

	if hasNextSeq {
		seq := nextSeq
		opts.SeqNum = &seq
		opts.Timestamp = nil
		opts.TailOffset = nil
		opts.Clamp = nil
	}

	if r.baseOpts != nil {
		if r.baseOpts.Count != nil {
			baseCount := *r.baseOpts.Count
			var remaining uint64
			if recordsRead >= baseCount {
				remaining = 0
			} else {
				remaining = baseCount - recordsRead
			}
			opts.Count = Uint64(remaining)
		}
		if r.baseOpts.Bytes != nil {
			baseBytes := *r.baseOpts.Bytes
			var remaining uint64
			if bytesRead >= baseBytes {
				remaining = 0
			} else {
				remaining = baseBytes - bytesRead
			}
			opts.Bytes = Uint64(remaining)
		}
		// Remaining wait budget for retry:
		// During catchup (tail not yet observed), the full wait is sent.
		// Once tailing, the wait budget is depleted based on time since
		// the last batch with tail info, which approximates how long the
		// server has been in its long polling state.
		if r.baseOpts.Wait != nil {
			waitSecs := *r.baseOpts.Wait
			if !lastTailAt.IsZero() {
				elapsed := time.Since(lastTailAt) + plannedDelay
				elapsedSecs := int32(elapsed / time.Second)
				if elapsedSecs >= waitSecs {
					waitSecs = 0
				} else {
					waitSecs = waitSecs - elapsedSecs
				}
			}
			opts.Wait = Int32(waitSecs)
		}
	}

	if opts.Count == nil && opts.Bytes == nil && opts.Wait == nil && opts.SeqNum == nil && opts.Timestamp == nil && opts.TailOffset == nil && opts.Until == nil && opts.Clamp == nil && opts.StreamConfig == nil {
		return nil
	}
	return opts
}

func (r *streamReader) runOnce(ctx context.Context, opts *ReadOptions) error {
	if opts != nil {
		logDebug(r.logger, "s2 read session run once args",
			"stream", string(r.streamClient.name),
			"seq_num", opts.SeqNum,
			"count", opts.Count,
			"bytes", opts.Bytes,
			"wait", opts.Wait,
			"clamp", opts.Clamp,
		)
	}

	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(r.streamClient.name)))
	if query := buildReadQueryParams(opts); query != "" {
		path += "?" + query
	}
	reqURL := r.streamClient.basinClient.baseURL + path

	ctx, capture := capturePoisonHandle(ctx)
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return newValidationError(fmt.Sprintf("cannot create request: %v", err))
	}

	req.Header.Set("Authorization", "Bearer "+r.streamClient.basinClient.accessToken)
	req.Header.Set("Accept", "application/protobuf")
	if encoding := r.streamClient.basinClient.compression.AcceptEncoding(); encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	req.Header.Set("Content-Type", "s2s/proto")
	if basinName := r.streamClient.basinClient.basinHeaderValue(); basinName != "" {
		req.Header.Set("s2-basin", basinName)
	}
	setEncryptionKeyHeader(req.Header, r.streamClient.encryptionKey)
	if opts != nil {
		if err := setStreamConfigHeader(req.Header, opts.StreamConfig); err != nil {
			return err
		}
	}

	// Spec T7b: bound the wait until a 2xx response begins, or until a non-2xx
	// body is read. The heartbeat watchdog below covers the 2xx body.
	requestTimeout := r.streamClient.basinClient.requestTimeout
	if requestTimeout <= 0 {
		requestTimeout = defaultRequestTimeout
	}
	responseTimer := time.AfterFunc(requestTimeout, func() { cancelReq(errReadRequestTimeout) })
	defer responseTimer.Stop()
	// An error decoded in full before the timer fired is kept, and so is a
	// non-2xx response whose body the timer cut off (spec T7).
	timedOut := func(err error) bool {
		var classified S2Error
		return errors.Is(context.Cause(reqCtx), errReadRequestTimeout) && !errors.As(err, &classified)
	}
	timeoutErr := &TimeoutError{
		Message: fmt.Sprintf("read session request timed out after %v", requestTimeout),
	}

	resp, err := r.streamClient.getHTTPClient().Do(req)
	if err != nil {
		if timedOut(err) {
			return timeoutErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		logDebug(r.logger, "s2 read session connect error", "stream", string(r.streamClient.name), "error", err)
		return transportError(err, "read session")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logDebug(r.logger, "s2 read session http status", "stream", string(r.streamClient.name), "status", resp.StatusCode)
		err := parseHTTPError(resp)
		if timedOut(err) {
			return timeoutErr
		}
		if shouldRetireConnection(err) {
			capture.poison()
		}
		if handled, stopErr := r.handleStopCondition416(ctx, opts, err); handled {
			return stopErr
		}
		return err
	}

	r.bodyMu.Lock()
	r.respBody = resp.Body
	r.bodyMu.Unlock()
	defer r.closeRespBody()
	if !responseTimer.Stop() {
		return timeoutErr // fired as the response began
	}

	frameReader := internalframing.NewFrameReader(resp.Body)
	tailTimer := time.NewTimer(tailWatchdogTimeout)
	defer tailTimer.Stop()
	declinedAdvice := false

	stopTailTimer := func() {
		if !tailTimer.Stop() {
			select {
			case <-tailTimer.C:
			default:
			}
		}
	}

	type frameResult struct {
		frame *internalframing.S2SFrame
		err   error
	}
	frameCh := make(chan frameResult, 1)

	go func() {
		for {
			frame, err := frameReader.ReadFrame()
			select {
			case frameCh <- frameResult{frame: frame, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var fr frameResult
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tailTimer.C:
			return &TimeoutError{
				Message: fmt.Sprintf("no batch received for %.0f seconds", tailWatchdogTimeout.Seconds()),
			}
		case fr = <-frameCh:
			// Network wait satisfied: stop the watchdog so consumer-delivery
			// time (handleRecord can block on the records channel) does not
			// count toward it. The timer is reset at the end of the loop body
			// when the next network wait begins. Mirrors the Rust SDK's
			// `timeout(20s, batches.next())` scope, which excludes yield.
			stopTailTimer()
		}

		if fr.err != nil {
			if fr.err == io.EOF && hasReadStopOption(opts) {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// The server ends a response cleanly only on a stop condition,
			// so any other end means the connection was lost.
			// A response cut off mid-frame is a lost connection too (spec T9).
			if fr.err == io.EOF || errors.Is(fr.err, io.ErrUnexpectedEOF) || isExpectedFrameReadError(fr.err) {
				logDebug(r.logger, "s2 read session response ended early", "stream", string(r.streamClient.name), "error", fr.err)
				return makeConnectionLostError(fr.err, "read session")
			}
			if errors.Is(fr.err, internalframing.ErrMalformedFrame) {
				logDebug(r.logger, "s2 read session malformed frame", "stream", string(r.streamClient.name), "error", fr.err)
				return makeProtocolError(fr.err, "read session frame")
			}
			logDebug(r.logger, "s2 read session frame error", "stream", string(r.streamClient.name), "error", fr.err)
			return makeConnectionLostError(fr.err, "read session")
		}

		body, err := fr.frame.DecompressedBody()
		if err != nil {
			logDebug(r.logger, "s2 read session frame decompress error", "stream", string(r.streamClient.name), "error", err)
			return makeProtocolError(err, "read session frame decompression")
		}

		if fr.frame.Terminal {
			if fr.frame.StatusCode == nil || *fr.frame.StatusCode < 300 || *fr.frame.StatusCode > 599 {
				logDebug(r.logger, "s2 read session invalid terminal status", "stream", string(r.streamClient.name), "status", formatTerminalStatus(fr.frame.StatusCode))
				return makeProtocolError(
					fmt.Errorf("terminal frame status out of range: %s", formatTerminalStatus(fr.frame.StatusCode)),
					"read session terminal frame",
				)
			}
			logDebug(r.logger, "s2 read session terminal error", "stream", string(r.streamClient.name), "status", *fr.frame.StatusCode)
			err := decodeAPIError(*fr.frame.StatusCode, body)
			if shouldRetireConnection(err) {
				capture.poison()
			}
			if handled, stopErr := r.handleStopCondition416(ctx, opts, err); handled {
				return stopErr
			}
			return err
		}

		batch, err := parseReadBatch(body)
		if err != nil {
			logDebug(r.logger, "s2 read session batch parse error", "stream", string(r.streamClient.name), "error", err)
			return err
		}
		logDebug(r.logger, "s2 read session batch", "stream", string(r.streamClient.name), "records", len(batch.Records))

		if err := r.checkBatch(batch); err != nil {
			return err
		}

		if batch.Tail != nil {
			logDebug(r.logger, "s2 read session batch tail", "stream", string(r.streamClient.name), "seq_num", batch.Tail.SeqNum)
			r.stateMu.Lock()
			if r.lastTailAt.IsZero() {
				r.lastTailAt = time.Now()
			}
			r.lastTail = batch.Tail
			r.stateMu.Unlock()
		}

		caughtUp := readBatchCaughtUp(batch)

		var next *StreamPosition
		if len(batch.Records) > 0 {
			// Snapshot full-batch accounting before filtering: limits and the
			// resume position must reflect every record read, including command
			// records that are filtered out of delivery.
			recordCount := uint64(len(batch.Records))
			var meteredBytes uint64
			for _, record := range batch.Records {
				meteredBytes += MeteredSequencedRecordBytes(record)
			}
			last := batch.Records[len(batch.Records)-1]
			next = &StreamPosition{SeqNum: last.SeqNum + 1, Timestamp: last.Timestamp}
			r.advanceState(recordCount, meteredBytes, last)

			if r.baseOpts != nil && r.baseOpts.IgnoreCommandRecords {
				batch.filterCommandRecords()
			}
		} else if batch.Tail != nil {
			// An empty batch with a tail resolves a relative or timestamp start (spec R7a, R11b).
			pos := r.advanceStateFromTail(batch.Tail)
			next = &pos
		}

		hasRecords := len(batch.Records) > 0
		if !caughtUp || hasRecords {
			r.caughtUp.setBehind()
		}

		if next != nil {
			r.batchesRead++
			delivery := readDelivery{records: batch.Records, next: next}
			if caughtUp {
				delivery.caughtUpTail = batch.Tail
				delivery.consumed = make(chan struct{})
			}
			if err := r.sendDelivery(ctx, delivery); err != nil {
				return err
			}
		}

		// Check after delivery so the resume position accounts for this batch.
		if fr.frame.ReconnectAdvised && !declinedAdvice {
			capture.poison()
			if r.advisedReconnects.shouldReconnect(time.Now()) {
				return errReconnectAdvised
			}
			declinedAdvice = true
		}

		tailTimer.Reset(tailWatchdogTimeout)
	}
}

// checkBatch rejects an invalid batch before it changes any session state
// (spec R6).
func (r *streamReader) checkBatch(batch *ReadBatch) error {
	r.stateMu.RLock()
	cursor := readCursor{seqNum: r.nextSeq, timestamp: r.nextTS, known: r.hasNextSeq}
	lastTail := r.lastTail
	r.stateMu.RUnlock()
	if err := validateReadBatch(batch, cursor, lastTail); err != nil {
		return makeProtocolError(err, "read session batch validation")
	}
	return nil
}

// readCursor is the position the next record must be at or past: the last
// record's seq_num + 1 and its timestamp, or the latest heartbeat's tail.
type readCursor struct {
	seqNum    uint64
	timestamp uint64
	known     bool
}

func validateReadBatch(batch *ReadBatch, cursor readCursor, lastTail *StreamPosition) error {
	tail := batch.Tail
	if len(batch.Records) == 0 && tail == nil {
		return errors.New("read batch was empty with no tail")
	}
	if tail != nil && lastTail != nil && (tail.SeqNum < lastTail.SeqNum || tail.Timestamp < lastTail.Timestamp) {
		return fmt.Errorf("read batch tail (%d, %d) regressed below last observed tail (%d, %d)",
			tail.SeqNum, tail.Timestamp, lastTail.SeqNum, lastTail.Timestamp)
	}

	if len(batch.Records) == 0 {
		if cursor.known && tail.SeqNum < cursor.seqNum {
			return fmt.Errorf("read heartbeat tail seq_num %d is below next_seq_num %d", tail.SeqNum, cursor.seqNum)
		}
		if cursor.known && tail.Timestamp < cursor.timestamp {
			return fmt.Errorf("read heartbeat tail timestamp %d is below cursor timestamp %d", tail.Timestamp, cursor.timestamp)
		}
		return nil
	}

	first := batch.Records[0]
	if cursor.known && first.SeqNum < cursor.seqNum {
		return fmt.Errorf("read batch contained seq_num %d below resolved cursor %d", first.SeqNum, cursor.seqNum)
	}
	if cursor.known && first.Timestamp < cursor.timestamp {
		return fmt.Errorf("read batch contained timestamp %d below cursor timestamp %d", first.Timestamp, cursor.timestamp)
	}
	for i := 1; i < len(batch.Records); i++ {
		prev, cur := batch.Records[i-1], batch.Records[i]
		if cur.SeqNum <= prev.SeqNum {
			return fmt.Errorf("read batch contained out-of-order or duplicate seq_num %d after %d", cur.SeqNum, prev.SeqNum)
		}
		if cur.Timestamp < prev.Timestamp {
			return fmt.Errorf("read batch contained decreasing timestamp %d after %d", cur.Timestamp, prev.Timestamp)
		}
	}

	last := batch.Records[len(batch.Records)-1]
	if last.SeqNum == math.MaxUint64 {
		return errors.New("read batch record seq_num MaxUint64 has no representable successor")
	}
	if tail != nil && (tail.SeqNum <= last.SeqNum || tail.Timestamp < last.Timestamp) {
		return fmt.Errorf("read batch tail (%d, %d) is not at or past last record (%d, %d)",
			tail.SeqNum, tail.Timestamp, last.SeqNum, last.Timestamp)
	}
	return nil
}

func (r *streamReader) advanceState(recordCount, meteredBytes uint64, last SequencedRecord) {
	r.stateMu.Lock()
	r.recordsRead += recordCount
	r.bytesRead += meteredBytes
	r.nextSeq = last.SeqNum + 1
	r.hasNextSeq = true
	r.nextTS = last.Timestamp
	r.lastTailAt = time.Now()
	r.stateMu.Unlock()
}

func (r *streamReader) advanceStateFromTail(tail *StreamPosition) StreamPosition {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.nextSeq = tail.SeqNum
	r.nextTS = tail.Timestamp
	r.hasNextSeq = true
	return StreamPosition{SeqNum: r.nextSeq, Timestamp: r.nextTS}
}

func (r *streamReader) shouldContinueAfterReducedWait(attemptOpts *ReadOptions, fetchedRecord bool) bool {
	if !fetchedRecord || r.baseOpts == nil || r.baseOpts.Wait == nil {
		return false
	}
	if attemptOpts == nil || attemptOpts.Wait == nil || *attemptOpts.Wait >= *r.baseOpts.Wait {
		return false
	}
	return !r.limitsReached()
}

func formatTerminalStatus(status *int) string {
	if status == nil {
		return "<missing>"
	}
	return strconv.Itoa(*status)
}

func hasNoWaitRemaining(opts *ReadOptions) bool {
	if opts == nil {
		return false
	}
	if opts.Wait != nil {
		return *opts.Wait == 0
	}
	return opts.Count != nil || opts.Bytes != nil || opts.Until != nil
}

// handleStopCondition416 implements spec R11d: once the start has been resolved,
// a resumed request with no wait remaining that receives 416 closes cleanly
// unless the 416 carries a tail behind the requested seq_num.
func (r *streamReader) handleStopCondition416(ctx context.Context, opts *ReadOptions, err error) (bool, error) {
	var s2Err *ServerError
	if !errors.As(err, &s2Err) || s2Err.Status != http.StatusRequestedRangeNotSatisfiable {
		return false, nil
	}
	r.stateMu.RLock()
	resolved := r.hasNextSeq
	r.stateMu.RUnlock()
	if !resolved || !hasNoWaitRemaining(opts) {
		return false, nil
	}
	var tailPtr *StreamPosition
	var rangeErr *ReadUnwrittenError
	if errors.As(err, &rangeErr) {
		tail := rangeErr.Tail
		tailPtr = &tail
	}
	if tailPtr != nil && opts != nil && opts.SeqNum != nil && tailPtr.SeqNum < *opts.SeqNum {
		return false, nil
	}
	if tailPtr != nil {
		tail := *tailPtr
		r.stateMu.Lock()
		if r.lastTail == nil || tail.SeqNum >= r.lastTail.SeqNum {
			tailCopy := tail
			r.lastTail = &tailCopy
		}
		if !r.hasNextSeq || tail.SeqNum > r.nextSeq {
			r.nextSeq = tail.SeqNum
			r.nextTS = tail.Timestamp
			r.hasNextSeq = true
		}
		nextSeq := r.nextSeq
		nextTS := r.nextTS
		r.stateMu.Unlock()

		delivery := readDelivery{
			next: &StreamPosition{SeqNum: nextSeq, Timestamp: nextTS},
		}
		if tail.SeqNum == nextSeq {
			tailCopy := tail
			delivery.caughtUpTail = &tailCopy
			delivery.consumed = make(chan struct{})
		}
		if sendErr := r.sendDelivery(ctx, delivery); sendErr != nil {
			return true, sendErr
		}
	}
	return true, nil
}

func (r *streamReader) sendDelivery(ctx context.Context, delivery readDelivery) error {
	select {
	case r.recordsCh <- delivery:
	case <-ctx.Done():
		return ctx.Err()
	}
	if delivery.consumed != nil {
		select {
		case <-delivery.consumed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

func readBatchCaughtUp(batch *ReadBatch) bool {
	if batch.Tail == nil {
		return false
	}
	n := len(batch.Records)
	return n == 0 || batch.Records[n-1].SeqNum+1 == batch.Tail.SeqNum
}

func hasReadStopOption(opts *ReadOptions) bool {
	return opts != nil && (opts.Count != nil || opts.Bytes != nil || opts.Until != nil || opts.Wait != nil)
}

func (r *streamReader) limitsReached() bool {
	if r.baseOpts == nil {
		return false
	}
	if r.baseOpts.Count != nil && r.recordsRead >= *r.baseOpts.Count {
		return true
	}
	if r.baseOpts.Bytes != nil && r.bytesRead >= *r.baseOpts.Bytes {
		return true
	}
	return false
}
