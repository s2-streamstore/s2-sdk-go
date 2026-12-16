package s2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	framing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

// Policy for retrying append operations.
type AppendRetryPolicy string

const (
	// Retry all append operations, including those that may have side effects (default).
	AppendRetryPolicyAll AppendRetryPolicy = "all"
	// Only retry append operations that are guaranteed to have no side effects.
	AppendRetryPolicyNoSideEffects AppendRetryPolicy = "no_side_effects"
)

func (p AppendRetryPolicy) isNoSideEffects() bool {
	return p == AppendRetryPolicyNoSideEffects
}

// Appends one or more records to the stream.
// For high-throughput sequential appends, use [AppendSession] instead.
// Append fails with a [ValidationError] if MatchSeqNum plus the number of
// records would exceed the largest uint64.
func (s *StreamClient) Append(ctx context.Context, input *AppendInput) (*AppendAck, error) {
	op := streamOp("append", BasinName(s.basinClient.name), s.name, false).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	prepared, _, err := prepareAppendInput(input)
	if err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(s.name)))
	pbInput := convertAppendInputToProto(prepared)

	httpClient := &httpClient{
		client:            s.basinClient.httpClient,
		requestTimeout:    s.basinClient.requestTimeout,
		connectionTimeout: s.basinClient.connectionTimeout,
		baseURL:           s.basinClient.baseURL,
		accessToken:       s.basinClient.accessToken.reveal(),
		logger:            s.logger,
		basinName:         s.basinClient.basinHeaderValue(),
		compression:       s.basinClient.compression,
	}

	ack, err := withAppendRetries(ctx, op, s.retry(), s.logger, func(ctx context.Context) (*AppendAck, error) {
		var pbAck pb.AppendAck
		if err := httpClient.requestProto(
			ctx,
			"POST",
			path,
			pbInput,
			&pbAck,
			s.encryptionKey,
			s.streamConfig,
		); err != nil {
			return nil, err
		}
		ack, err := decodeAppendAck(&pbAck, "append ack")
		if err != nil {
			return nil, err
		}
		if err := checkAppendAck(ack, len(prepared.Records), prepared.MatchSeqNum, nil); err != nil {
			return nil, makeProtocolError(err, "append ack")
		}
		return ack, nil
	})

	if err != nil {
		return nil, err
	}

	return ack, nil
}

type transportAppendSession struct {
	streamClient      *StreamClient
	acksCh            chan *AppendAck
	ackAdvisedCh      chan bool
	errorsCh          chan error
	closed            chan struct{}
	closeOnce         sync.Once
	mu                sync.Mutex
	conn              *http.Response
	requestWriter     io.WriteCloser
	pendingWrites     int
	terminalErr       error
	reconnectAdvised  atomic.Bool
	reconnectDeclined atomic.Bool
	advicePending     atomic.Int32
	// adviceGate is open (non-nil) while reconnect advice is awaiting an
	// accept or decline decision from readAcks, so appendRequestBody.Read
	// holds queued frames off the advised request until decided (spec T6a).
	adviceGate  chan struct{}
	ackReceived atomic.Bool
	// claimed is set once the session claims this request's failure; nothing
	// more is sent on it.
	claimed atomic.Bool
	// settled is set once that failure was handled: a batch sent only on
	// settled requests was either marked uncertain or not appended.
	settled       atomic.Bool
	poisonCapture *poisonCapture
	// stopTimer stops the timeouts that bound the wait for the response to
	// begin (spec T7a, T7b).
	stopTimer func() error
	// reqCtx is the per-request context passed to http.Client.Do, canceled
	// when the request times out or the attempt ends.
	reqCtx context.Context
	// cancelRequest resets the request, so ending the attempt frees its
	// stream even before the response starts (spec T10).
	cancelRequest context.CancelFunc
	// halfClosed defers closing the request to the in-progress write, if
	// any, so a frame is never cut short.
	halfClosed bool
	writing    bool
	// awaitingResponse is set from when a real request starts until its 200
	// response begins. Batches are timed for acks only after that (spec T7c).
	awaitingResponse atomic.Bool
	// reading is set once the response reader runs: from then on the
	// response decides how the request ends (spec T10).
	reading atomic.Bool
	// sendStopped is set once a write failed; nothing more is sent.
	sendStopped    atomic.Bool
	sendFailed     chan error
	sendFailedOnce sync.Once
	// ackTimeout carries the signal that the oldest batch's ack timer
	// expired.
	ackTimeout     chan struct{}
	ackTimeoutOnce sync.Once
	// onResponse, if set, runs once the 200 response begins.
	onResponse func(*transportAppendSession)
	// resolved, if set, is closed once the request has an outcome: an error
	// recorded as terminalErr, or a response.
	resolved chan struct{}
}

// errAppendHalfClosed reports that an input was not sent because the request
// was half-closed for a reconnect.
var errAppendHalfClosed = errors.New("append request half-closed")

// errAppendRequestClosed reports a write to a request that already ended. It
// is internal: the session decides from how the request ended whether to
// retry, so it must not read as the caller-facing SessionClosedError.
var errAppendRequestClosed = errors.New("append request closed")

func (s *StreamClient) createAppendSession(ctx context.Context, onResponse func(*transportAppendSession)) (*transportAppendSession, error) {
	if s.appendSessionFactory != nil {
		return s.appendSessionFactory(ctx)
	}
	logDebug(s.logger, "transport: creating append session",
		"stream", string(s.name))

	session := &transportAppendSession{
		streamClient: s,
		acksCh:       make(chan *AppendAck, appendAckChannelBuffer),
		ackAdvisedCh: make(chan bool, appendAckChannelBuffer),
		errorsCh:     make(chan error, 1),
		closed:       make(chan struct{}),
		onResponse:   onResponse,
		resolved:     make(chan struct{}),
	}

	if err := session.start(ctx); err != nil {
		logDebug(s.logger, "transport: append session start failed",
			"stream", string(s.name),
			"error", err)
		return nil, err
	}

	logDebug(s.logger, "transport: append session started",
		"stream", string(s.name))

	return session, nil
}

// errorCloser is implemented by request body writers that unblock with a
// specific error (both appendRequestBody and io.PipeWriter).
type errorCloser interface {
	CloseWithError(error) error
}

type frameWriteReq struct {
	frame  []byte
	onRead func() error
	done   chan error
}

// appendRequestBody is an unbuffered synchronous pipe between AppendSession's
// writer and net/http's request body reader. It invokes onRead synchronously
// before handing the first byte of a frame to the transport, fixing the sent
// boundary atomically with attempt end (spec Terms, T10).
type appendRequestBody struct {
	writes    chan frameWriteReq
	halfDone  chan struct{}
	closed    chan struct{}
	halfOnce  sync.Once
	closeOnce sync.Once
	errMu     sync.Mutex
	closeErr  error

	// Owned exclusively by Read (called serially by net/http).
	cur     []byte
	curDone chan error
}

func newAppendRequestBody() *appendRequestBody {
	return &appendRequestBody{
		writes:   make(chan frameWriteReq),
		halfDone: make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

func (b *appendRequestBody) getCloseErr() error {
	b.errMu.Lock()
	defer b.errMu.Unlock()
	if b.closeErr != nil {
		return b.closeErr
	}
	return io.ErrClosedPipe
}

func (b *appendRequestBody) abortCurrent() {
	if b.curDone != nil {
		b.curDone <- b.getCloseErr()
		b.curDone = nil
		b.cur = nil
	}
}

func (b *appendRequestBody) WriteFrame(frame []byte, onRead func() error) error {
	if len(frame) == 0 {
		return nil
	}
	select {
	case <-b.closed:
		return b.getCloseErr()
	case <-b.halfDone:
		return errAppendHalfClosed
	default:
	}
	done := make(chan error, 1)
	select {
	case b.writes <- frameWriteReq{frame: frame, onRead: onRead, done: done}:
	case <-b.closed:
		return b.getCloseErr()
	case <-b.halfDone:
		return errAppendHalfClosed
	}
	select {
	case err := <-done:
		return err
	case <-b.closed:
		return b.getCloseErr()
	}
}

func (b *appendRequestBody) Write(p []byte) (int, error) {
	if err := b.WriteFrame(p, nil); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (b *appendRequestBody) Read(p []byte) (int, error) {
	select {
	case <-b.closed:
		b.abortCurrent()
		return 0, b.getCloseErr()
	default:
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(b.cur) == 0 {
		select {
		case <-b.closed:
			return 0, b.getCloseErr()
		case req := <-b.writes:
			// Prioritize a concurrent close or half-close over starting a new frame.
			select {
			case <-b.closed:
				err := b.getCloseErr()
				req.done <- err
				return 0, err
			case <-b.halfDone:
				req.done <- errAppendHalfClosed
				return 0, io.EOF
			default:
			}
			if req.onRead != nil {
				if err := req.onRead(); err != nil {
					if errors.Is(err, errAppendHalfClosed) {
						_ = b.HalfClose()
						req.done <- errAppendHalfClosed
						return 0, io.EOF
					}
					_ = b.CloseWithError(err)
					req.done <- b.getCloseErr()
					return 0, b.getCloseErr()
				}
			}
			b.cur = req.frame
			b.curDone = req.done
		case <-b.halfDone:
			select {
			case <-b.closed:
				return 0, b.getCloseErr()
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(p, b.cur)
	b.cur = b.cur[n:]
	if len(b.cur) == 0 {
		b.curDone <- nil
		b.curDone = nil
	}
	return n, nil
}

func (b *appendRequestBody) HalfClose() error {
	b.halfOnce.Do(func() { close(b.halfDone) })
	return nil
}

func (b *appendRequestBody) CloseWithError(err error) error {
	b.closeOnce.Do(func() {
		if err == nil {
			err = io.ErrClosedPipe
		}
		b.errMu.Lock()
		b.closeErr = err
		b.errMu.Unlock()
		close(b.closed)
	})
	return nil
}

func (b *appendRequestBody) isClosed() bool {
	select {
	case <-b.closed:
		return true
	default:
		return false
	}
}

func (b *appendRequestBody) Close() error {
	return b.CloseWithError(nil)
}

func (p *transportAppendSession) start(ctx context.Context) error {
	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(p.streamClient.name)))
	reqURL := p.streamClient.basinClient.baseURL + path

	reqBody := newAppendRequestBody()

	ctx, capture := capturePoisonHandle(ctx)
	p.poisonCapture = capture

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, reqBody)
	if err != nil {
		return newValidationError(fmt.Sprintf("cannot create request: %v", err))
	}

	req.Header.Set("Authorization", "Bearer "+p.streamClient.basinClient.accessToken.reveal())
	req.Header.Set("Accept", "application/protobuf")
	req.Header.Set("Accept-Encoding", p.streamClient.basinClient.compression.AcceptEncoding())
	req.Header.Set("Content-Type", "s2s/proto")
	if basinName := p.streamClient.basinClient.basinHeaderValue(); basinName != "" {
		req.Header.Set("s2-basin", basinName)
	}
	setEncryptionKeyHeader(req.Header, p.streamClient.encryptionKey)
	if err := setStreamConfigHeader(req.Header, p.streamClient.streamConfig); err != nil {
		return err
	}

	reqCtx, cancelCause := context.WithCancelCause(ctx)
	requestTimeout := p.streamClient.basinClient.requestTimeout
	connectionTimeout := p.streamClient.basinClient.connectionTimeout
	reqCtx, p.stopTimer = timeRequest(reqCtx, cancelCause, requestTimeout, connectionTimeout)
	req = req.WithContext(reqCtx)
	p.awaitingResponse.Store(true)
	p.mu.Lock()
	p.requestWriter = reqBody
	p.reqCtx = reqCtx
	p.cancelRequest = func() { cancelCause(nil) }
	p.mu.Unlock()

	go p.connectAndRead(req, reqBody, requestTimeout, connectionTimeout)

	return nil
}

// stopResponseTimer stops the request timeout once the request has an
// outcome. It returns the cause of a timeout that already expired, or nil.
func (p *transportAppendSession) stopResponseTimer() error {
	if p.stopTimer == nil {
		return nil
	}
	return p.stopTimer()
}

func (p *transportAppendSession) connectAndRead(req *http.Request, pipeWriter errorCloser, requestTimeout, connectionTimeout time.Duration) {
	defer close(p.resolved)
	defer func() { _ = p.stopResponseTimer() }()
	resp, err := p.streamClient.getHTTPClient().Do(req)
	// timedOut is the error for a request whose timer fired, or nil.
	timedOut := func(err error) S2Error {
		return requestTimeoutError(req.Context(), err, "append session request", requestTimeout, connectionTimeout)
	}
	if err != nil {
		if timeoutErr := timedOut(err); timeoutErr != nil {
			if shouldRetireConnection(timeoutErr) {
				p.poisonCapture.poison()
			}
			p.recordTerminalError(timeoutErr)
			pipeWriter.CloseWithError(timeoutErr)
			p.reportError(timeoutErr)
			return
		}
	}
	if err != nil && p.isClosed() {
		// The attempt ended and canceled the request.
		pipeWriter.CloseWithError(errAppendRequestClosed)
		p.endUnread()
		return
	}
	if err != nil {
		err = transportError(req.Context(), err, "append session")
		p.recordTerminalError(err)
		pipeWriter.CloseWithError(err)
		logDebug(p.streamClient.logger, "pipelined append session connect error",
			"stream", string(p.streamClient.name),
			"error", err)
		p.reportError(err)
		return
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// A body the request timeout cuts off still fails with the
		// response's status (spec T7).
		apiErr := parseHTTPError(resp, p.streamClient.basinClient.compression)
		if shouldRetireConnection(apiErr) || errors.Is(context.Cause(req.Context()), errRequestTimedOut) {
			p.poisonCapture.poison()
		}
		p.recordTerminalError(apiErr)
		pipeWriter.CloseWithError(apiErr)
		p.reportError(apiErr)
		return
	}
	// Any other 2xx isn't an s2s session (spec T9).
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		err := makeProtocolError(fmt.Errorf("expected status 200, got %d", resp.StatusCode), "append session")
		p.recordTerminalError(err)
		pipeWriter.CloseWithError(err)
		p.reportError(err)
		return
	}
	if err := checkSessionResponseEncoding(resp.Header, "append session"); err != nil {
		resp.Body.Close()
		p.recordTerminalError(err)
		pipeWriter.CloseWithError(err)
		p.reportError(err)
		return
	}
	// The timer may have fired as the response began. It cancels the
	// request, so this is a timeout, not a response to read. Its callback
	// may not have canceled the request yet, so the cause comes from stop.
	// A request closed in the meantime ends as closed, below.
	if fired := p.stopResponseTimer(); fired != nil && !p.isClosed() {
		timeoutErr := timeoutError(req.Context(), fired, "append session request", requestTimeout, connectionTimeout)
		if shouldRetireConnection(timeoutErr) {
			p.poisonCapture.poison()
		}
		resp.Body.Close()
		p.recordTerminalError(timeoutErr)
		pipeWriter.CloseWithError(timeoutErr)
		p.reportError(timeoutErr)
		return
	}

	p.mu.Lock()
	select {
	case <-p.closed:
		p.mu.Unlock()
		resp.Body.Close()
		p.endUnread()
		return
	default:
	}
	p.conn = resp
	p.reading.Store(true)
	p.mu.Unlock()
	_ = p.stopResponseTimer()
	p.awaitingResponse.Store(false)

	// A request closed in the meantime no longer times its batches.
	if p.onResponse != nil && !p.isClosed() {
		p.onResponse(p)
	}
	go p.readAcksLoop(resp)
}

// endUnread closes the channels of a request that ended before its response
// was read, so the session stops waiting on it.
func (p *transportAppendSession) endUnread() {
	close(p.errorsCh)
	close(p.acksCh)
}

// failSend stops sending on the request after a failed write. The response
// decides how the request ends; err is used only if there is none to read.
func (p *transportAppendSession) failSend(err error) {
	p.sendStopped.Store(true)
	select {
	case p.sendFailedCh() <- err:
	default:
	}
}

// signalAckTimeout tells the reader that the oldest batch's ack timer
// expired.
func (p *transportAppendSession) signalAckTimeout() {
	select {
	case p.ackTimeoutCh() <- struct{}{}:
	default:
	}
}

func (p *transportAppendSession) ackTimeoutCh() chan struct{} {
	p.ackTimeoutOnce.Do(func() { p.ackTimeout = make(chan struct{}, 1) })
	return p.ackTimeout
}

func (p *transportAppendSession) sendFailedCh() chan error {
	p.sendFailedOnce.Do(func() { p.sendFailed = make(chan error, 1) })
	return p.sendFailed
}

func (p *transportAppendSession) reportError(err error) {
	if err == nil {
		return
	}
	p.recordTerminalError(err)
	select {
	case <-p.closed:
	case p.errorsCh <- err:
	default:
	}
}

func (p *transportAppendSession) reportErrorIfOpen(err error) {
	select {
	case <-p.closed:
		return
	default:
		p.reportError(err)
	}
}

func (p *transportAppendSession) recordTerminalError(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.terminalErr == nil {
		p.terminalErr = err
	}
	p.mu.Unlock()
}

func (p *transportAppendSession) terminalError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.terminalErr
}

func (p *transportAppendSession) marshalInput(input *AppendInput) ([]byte, error) {
	pbInput := convertAppendInputToProto(input)

	frame, err := framing.MarshalProtoFrame(pbInput, p.streamClient.basinClient.compression)
	if err != nil {
		return nil, newValidationError(fmt.Sprintf("cannot encode append input: %v", err))
	}
	return frame, nil
}

// beginWrite reserves the request writer for a single frame write. Callers
// must pair a successful beginWrite with writeFrame.
func (p *transportAppendSession) beginWrite() (io.WriteCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A handover may close the request right after half-closing it, or
	// reconnect advice may already be awaiting a decision; either way, hold
	// new batches off the advised request (spec T6a).
	if p.halfClosed || p.holdInputsForReconnect() {
		return nil, errAppendHalfClosed
	}
	if p.isClosed() || p.requestWriter == nil {
		if p.terminalErr != nil {
			return nil, p.terminalErr
		}
		return nil, errAppendRequestClosed
	}
	p.writing = true
	return p.requestWriter, nil
}

func (p *transportAppendSession) writeFrame(writer io.WriteCloser, frame []byte, onRead func() error) error {
	var err error
	if body, ok := writer.(*appendRequestBody); ok {
		err = body.WriteFrame(frame, onRead)
	} else {
		_, err = writer.Write(frame)
	}
	p.finishWrite()
	if err != nil {
		if errors.Is(err, errAppendHalfClosed) {
			return errAppendHalfClosed
		}
		// The transport may stop reading the request before Do returns its
		// error, such as a refused connection. That error explains the
		// failed write, so wait for it.
		if p.resolved != nil {
			select {
			case <-p.resolved:
			case <-p.closed:
			}
		}
		if terminalErr := p.terminalError(); terminalErr != nil {
			return terminalErr
		}
		if p.isClosed() {
			return errAppendRequestClosed
		}
		return makeConnectionLostError(err, "append session write")
	}

	return nil
}

func (p *transportAppendSession) appendInput(input *AppendInput) error {
	frame, err := p.marshalInput(input)
	if err != nil {
		return err
	}
	writer, err := p.beginWrite()
	if err != nil {
		return err
	}
	if _, ok := writer.(*appendRequestBody); ok {
		return p.writeFrame(writer, frame, func() error {
			p.markWriteSignalled()
			return nil
		})
	}
	p.markWriteSignalled()
	return p.writeFrame(writer, frame, nil)
}

func (p *transportAppendSession) ReconnectAdvised() bool {
	return p.reconnectAdvised.Load()
}

func (p *transportAppendSession) holdInputsForReconnect() bool {
	return p.advicePending.Load() > 0 || (p.ReconnectAdvised() && !p.reconnectDeclined.Load())
}

func (p *transportAppendSession) reconnectAdviceGate() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.adviceGate
}

func (p *transportAppendSession) releaseAdviceGateLocked() {
	if p.adviceGate != nil {
		close(p.adviceGate)
		p.adviceGate = nil
	}
}

func (p *transportAppendSession) reqCanceled() bool {
	p.mu.Lock()
	ctx := p.reqCtx
	p.mu.Unlock()
	return ctx != nil && ctx.Err() != nil
}

func (p *transportAppendSession) declineReconnect() {
	p.mu.Lock()
	if cur := p.advicePending.Load(); cur > 0 {
		if p.advicePending.Add(-1) <= 0 {
			p.reconnectDeclined.Store(true)
			p.releaseAdviceGateLocked()
		}
	} else {
		p.reconnectDeclined.Store(true)
		p.releaseAdviceGateLocked()
	}
	p.mu.Unlock()
}

func (p *transportAppendSession) isHalfClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.halfClosed
}

// halfClose ends input while acknowledgements remain readable.
func (p *transportAppendSession) halfClose() {
	p.mu.Lock()
	p.halfClosed = true
	p.releaseAdviceGateLocked()
	var requestWriter io.WriteCloser
	if !p.writing {
		requestWriter, p.requestWriter = p.requestWriter, nil
	}
	p.mu.Unlock()

	closeRequestWriterHalf(requestWriter)
}

func (p *transportAppendSession) finishWrite() {
	p.mu.Lock()
	p.writing = false
	var requestWriter io.WriteCloser
	if p.halfClosed {
		requestWriter, p.requestWriter = p.requestWriter, nil
	}
	p.mu.Unlock()

	closeRequestWriterHalf(requestWriter)
}

func closeRequestWriterHalf(requestWriter io.WriteCloser) {
	if requestWriter == nil {
		return
	}
	if hc, ok := requestWriter.(interface{ HalfClose() error }); ok {
		_ = hc.HalfClose()
		return
	}
	_ = requestWriter.Close()
}

func (p *transportAppendSession) markWriteSignalled() {
	p.mu.Lock()
	p.pendingWrites++
	p.mu.Unlock()
}

func (p *transportAppendSession) markAckReceived() {
	p.ackReceived.Store(true)
	p.mu.Lock()
	if p.pendingWrites > 0 {
		p.pendingWrites--
	}
	p.mu.Unlock()
}

func (p *transportAppendSession) effectSignalled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pendingWrites > 0
}

func (p *transportAppendSession) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)

		p.mu.Lock()
		p.releaseAdviceGateLocked()
		requestWriter := p.requestWriter
		p.requestWriter = nil
		conn := p.conn
		p.conn = nil
		cancelRequest := p.cancelRequest
		p.mu.Unlock()

		if requestWriter != nil {
			requestWriter.Close()
		}
		// Close the response body before canceling the request context so
		// net/http removes the HTTP/2 stream before CloseIdleConnections runs
		// on a retired connection (spec C13c).
		if conn != nil {
			conn.Body.Close()
		}
		if cancelRequest != nil {
			cancelRequest()
		}
	})
	return nil
}

func (p *transportAppendSession) isClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

func (p *transportAppendSession) readAcksLoop(conn *http.Response) {
	defer conn.Body.Close()
	defer p.Close()
	defer close(p.acksCh)
	defer close(p.errorsCh)

	frameReader := framing.NewFrameReader(conn.Body)

	for {
		frame, err := frameReader.ReadFrame()
		if err != nil {
			// A response cut off mid-frame is a lost connection (spec T9).
			// Record it before closing so blocked writes report it too.
			if errors.Is(err, io.ErrUnexpectedEOF) {
				p.reportErrorIfOpen(makeConnectionLostError(err, "append session"))
				return
			}
			if isExpectedFrameReadError(err) {
				return
			}
			if errors.Is(err, framing.ErrMalformedFrame) {
				p.reportErrorIfOpen(makeProtocolError(err, "append session frame"))
				return
			}
			p.reportErrorIfOpen(makeConnectionLostError(err, "append session"))
			return
		}

		if err := p.handleFrame(frame); err != nil {
			p.reportErrorIfOpen(err)
			return
		}
	}
}

func (p *transportAppendSession) handleFrame(frame *framing.S2SFrame) error {
	if err := checkFrameCompression(frame, p.streamClient.basinClient.compression, "append session frame"); err != nil {
		return err
	}
	body, err := frame.DecompressedBody()
	if err != nil {
		return makeProtocolError(err, "append session frame decompression")
	}

	if frame.Terminal {
		if frame.StatusCode == nil || *frame.StatusCode < 300 || *frame.StatusCode > 599 {
			return makeProtocolError(
				fmt.Errorf("terminal frame status out of range: %s", formatTerminalStatus(frame.StatusCode)),
				"append session terminal frame",
			)
		}
		err := decodeAPIError(*frame.StatusCode, body)
		if shouldRetireConnection(err) {
			p.poisonCapture.poison()
		}
		return err
	}

	var pbAck pb.AppendAck
	if err := proto.Unmarshal(body, &pbAck); err != nil {
		return makeProtocolError(err, "append session ack decode")
	}

	ack, err := decodeAppendAck(&pbAck, appendSessionAckContext)
	if err != nil {
		return err
	}

	if frame.ReconnectAdvised {
		p.mu.Lock()
		p.advicePending.Add(1)
		if p.adviceGate == nil && !p.halfClosed && !p.isClosed() {
			p.adviceGate = make(chan struct{})
		}
		p.reconnectDeclined.Store(false)
		p.mu.Unlock()
		if !p.reconnectAdvised.Swap(true) {
			p.poisonCapture.poison()
		}
	}

	if p.ackAdvisedCh != nil {
		select {
		case p.ackAdvisedCh <- frame.ReconnectAdvised:
		case <-p.closed:
			return nil
		}
	}

	select {
	case p.acksCh <- ack:
	case <-p.closed:
	}

	return nil
}

func convertAppendInputToProto(input *AppendInput) *pb.AppendInput {
	if input == nil {
		return nil
	}

	headerCount := 0
	for _, record := range input.Records {
		headerCount += len(record.Headers)
	}

	recordValues := make([]pb.AppendRecord, len(input.Records))
	pbRecords := make([]*pb.AppendRecord, len(input.Records))
	headerValues := make([]pb.Header, headerCount)
	headerPtrs := make([]*pb.Header, headerCount)
	headerOffset := 0
	for i, record := range input.Records {
		pbRecord := &recordValues[i]
		pbRecord.Timestamp = record.Timestamp

		if len(record.Headers) > 0 {
			end := headerOffset + len(record.Headers)
			pbRecord.Headers = headerPtrs[headerOffset:end:end]
			for j, header := range record.Headers {
				pbHeader := &headerValues[headerOffset+j]
				pbHeader.Name = header.Name
				pbHeader.Value = header.Value
				pbRecord.Headers[j] = pbHeader
			}
			headerOffset = end
		}

		if len(record.Body) > 0 {
			pbRecord.Body = record.Body
		}

		pbRecords[i] = pbRecord
	}

	return &pb.AppendInput{
		Records:      pbRecords,
		MatchSeqNum:  input.MatchSeqNum,
		FencingToken: input.FencingToken,
	}
}
