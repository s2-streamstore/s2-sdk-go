package s2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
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
	AppendRetryPolicyNoSideEffects AppendRetryPolicy = "noSideEffects"

	// The spec's spelling. Treated as AppendRetryPolicyNoSideEffects, so a
	// policy read from configuration never silently falls back to all.
	appendRetryPolicyNoSideEffectsSpec AppendRetryPolicy = "no_side_effects"
)

func (p AppendRetryPolicy) isNoSideEffects() bool {
	return p == AppendRetryPolicyNoSideEffects || p == appendRetryPolicyNoSideEffectsSpec
}

// Appends one or more records to the stream.
// All records in a single append call must use the same format (either all string or all bytes).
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
		client:      s.basinClient.httpClient,
		baseURL:     s.basinClient.baseURL,
		accessToken: s.basinClient.accessToken,
		logger:      s.logger,
		basinName:   s.basinClient.basinHeaderValue(),
		compression: s.basinClient.compression,
	}

	ack, err := withAppendRetries(ctx, op, s.basinClient.retryConfig, s.logger, func(ctx context.Context) (*AppendAck, error) {
		var pbAck pb.AppendAck
		if err := httpClient.requestProto(
			ctx,
			"POST",
			path,
			pbInput,
			&pbAck,
			s.encryptionKey,
			prepared.StreamConfig,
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
	streamConfig      *StreamConfig
	acksCh            chan *AppendAck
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
	ackReceived       atomic.Bool
	// claimed is set once the session claims this request's failure; nothing
	// more is sent on it.
	claimed atomic.Bool
	// settled is set once that failure was handled: a batch sent only on
	// settled requests was either marked uncertain or not appended.
	settled       atomic.Bool
	poisonCapture *poisonCapture
	// responseTimer bounds the wait for the response to begin (spec T7b).
	responseTimer *time.Timer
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
	onResponse func()
	// resolved, if set, is closed once the request has an outcome: an error
	// recorded as terminalErr, or a response.
	resolved chan struct{}
}

// errAppendHalfClosed reports that an input was not sent because the request
// was half-closed for a reconnect.
var errAppendHalfClosed = errors.New("append request half-closed")

// errAppendRequestTimeout is the cancel cause of a request whose response did
// not begin within the request timeout (spec T7b).
var errAppendRequestTimeout = errors.New("append request timed out")

// errAppendConnectTimeout is the cancel cause of a request that got no
// connection within the connection timeout (spec T7a).
var errAppendConnectTimeout = errors.New("append request got no connection")

// errAppendRequestClosed reports a write to a request that already ended. It
// is internal: the session decides from how the request ended whether to
// retry, so it must not read as the caller-facing SessionClosedError.
var errAppendRequestClosed = errors.New("append request closed")

func (s *StreamClient) createAppendSession(ctx context.Context, streamConfig *StreamConfig, onResponse func()) (*transportAppendSession, error) {
	if s.appendSessionFactory != nil {
		return s.appendSessionFactory(ctx)
	}
	logDebug(s.logger, "transport: creating append session",
		"stream", string(s.name))

	session := &transportAppendSession{
		streamClient: s,
		streamConfig: streamConfig,
		acksCh:       make(chan *AppendAck, appendAckChannelBuffer),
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

func (p *transportAppendSession) start(ctx context.Context) error {
	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(p.streamClient.name)))
	reqURL := p.streamClient.basinClient.baseURL + path

	pipeReader, pipeWriter := io.Pipe()

	ctx, capture := capturePoisonHandle(ctx)
	p.poisonCapture = capture

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, pipeReader)
	if err != nil {
		return newValidationError(fmt.Sprintf("cannot create request: %v", err))
	}

	req.Header.Set("Authorization", "Bearer "+p.streamClient.basinClient.accessToken)
	req.Header.Set("Accept", "application/protobuf")
	if encoding := p.streamClient.basinClient.compression.AcceptEncoding(); encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	req.Header.Set("Content-Type", "s2s/proto")
	if basinName := p.streamClient.basinClient.basinHeaderValue(); basinName != "" {
		req.Header.Set("s2-basin", basinName)
	}
	setEncryptionKeyHeader(req.Header, p.streamClient.encryptionKey)
	if err := setStreamConfigHeader(req.Header, p.streamConfig); err != nil {
		return err
	}

	reqCtx, cancelCause := context.WithCancelCause(ctx)
	req = req.WithContext(reqCtx)
	// The request timeout runs from when the request has a connection.
	// Until then the connection timeout bounds the wait for one, which may
	// be queued behind another request's dial (spec T7a, T7b). A transport
	// that reports neither event is timed from the start.
	requestTimeout := p.streamClient.basinClient.requestTimeout
	connectionTimeout := p.streamClient.basinClient.connectionTimeout
	if requestTimeout > 0 {
		var connecting atomic.Bool
		timer := time.AfterFunc(requestTimeout, func() {
			if connecting.Load() {
				cancelCause(errAppendConnectTimeout)
			} else {
				cancelCause(errAppendRequestTimeout)
			}
		})
		p.responseTimer = timer
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GetConn: func(string) {
				connecting.Store(true)
				if connectionTimeout > 0 {
					timer.Reset(connectionTimeout)
				} else {
					timer.Stop()
				}
			},
			GotConn: func(httptrace.GotConnInfo) {
				connecting.Store(false)
				timer.Reset(requestTimeout)
			},
		}))
	}
	p.awaitingResponse.Store(true)
	p.mu.Lock()
	p.requestWriter = pipeWriter
	p.cancelRequest = func() { cancelCause(nil) }
	p.mu.Unlock()

	go p.connectAndRead(req, pipeWriter, requestTimeout, connectionTimeout)

	return nil
}

// stopResponseTimer stops the request timeout once the request has an
// outcome.
func (p *transportAppendSession) stopResponseTimer() {
	if p.responseTimer != nil {
		p.responseTimer.Stop()
	}
}

func (p *transportAppendSession) connectAndRead(req *http.Request, pipeWriter *io.PipeWriter, requestTimeout, connectionTimeout time.Duration) {
	defer close(p.resolved)
	defer p.stopResponseTimer()
	resp, err := p.streamClient.getHTTPClient().Do(req)
	// timedOut is the error for a request whose timer fired, or nil.
	timedOut := func() error {
		switch cause := context.Cause(req.Context()); {
		case errors.Is(cause, errAppendRequestTimeout):
			return &TimeoutError{Message: fmt.Sprintf("append request timed out after %v", requestTimeout)}
		case errors.Is(cause, errAppendConnectTimeout):
			return &ConnectError{Message: fmt.Sprintf("failed to connect during append session: no connection within %v", connectionTimeout)}
		}
		return nil
	}
	if err != nil {
		if timeoutErr := timedOut(); timeoutErr != nil {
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
		err = transportError(err, "append session")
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
		apiErr := parseHTTPError(resp)
		if shouldRetireConnection(apiErr) {
			p.poisonCapture.poison()
		}
		pipeWriter.CloseWithError(apiErr)
		p.reportError(apiErr)
		return
	}
	// Any other 2xx isn't an s2s session (spec T9).
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		err := makeProtocolError(fmt.Errorf("expected status 200, got %d", resp.StatusCode), "append session")
		pipeWriter.CloseWithError(err)
		p.reportError(err)
		return
	}
	// The timer may have fired as the response began. It already canceled
	// the request, so this is a timeout, not a response to read.
	p.stopResponseTimer()
	if timeoutErr := timedOut(); timeoutErr != nil {
		resp.Body.Close()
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
	p.stopResponseTimer()
	p.awaitingResponse.Store(false)

	// A request closed in the meantime no longer times its batches.
	if p.onResponse != nil && !p.isClosed() {
		p.onResponse()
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
	// A handover may close the request right after half-closing it; the
	// input was still never written, so report it as refused, not failed.
	if p.halfClosed {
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

func (p *transportAppendSession) writeFrame(writer io.WriteCloser, frame []byte) error {
	p.markWriteSignalled()
	_, err := writer.Write(frame)
	p.finishWrite()
	if err != nil {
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
	return p.writeFrame(writer, frame)
}

func (p *transportAppendSession) ReconnectAdvised() bool {
	return p.reconnectAdvised.Load()
}

func (p *transportAppendSession) holdInputsForReconnect() bool {
	return p.ReconnectAdvised() && !p.reconnectDeclined.Load()
}

func (p *transportAppendSession) declineReconnect() {
	p.reconnectDeclined.Store(true)
}

// halfClose ends input while acknowledgements remain readable.
func (p *transportAppendSession) halfClose() {
	p.mu.Lock()
	p.halfClosed = true
	var requestWriter io.WriteCloser
	if !p.writing {
		requestWriter, p.requestWriter = p.requestWriter, nil
	}
	p.mu.Unlock()

	if requestWriter != nil {
		requestWriter.Close()
	}
}

func (p *transportAppendSession) finishWrite() {
	p.mu.Lock()
	p.writing = false
	var requestWriter io.WriteCloser
	if p.halfClosed {
		requestWriter, p.requestWriter = p.requestWriter, nil
	}
	p.mu.Unlock()

	if requestWriter != nil {
		requestWriter.Close()
	}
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
		requestWriter := p.requestWriter
		p.requestWriter = nil
		conn := p.conn
		p.conn = nil
		cancelRequest := p.cancelRequest
		p.mu.Unlock()

		if cancelRequest != nil {
			cancelRequest()
		}

		if requestWriter != nil {
			requestWriter.Close()
		}
		if conn != nil {
			conn.Body.Close()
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

	if frame.ReconnectAdvised {
		if !p.reconnectAdvised.Swap(true) {
			p.poisonCapture.poison()
		}
		p.reconnectDeclined.Store(false)
	}

	var pbAck pb.AppendAck
	if err := proto.Unmarshal(body, &pbAck); err != nil {
		return makeProtocolError(err, "append session ack decode")
	}

	ack, err := decodeAppendAck(&pbAck, appendSessionAckContext)
	if err != nil {
		return err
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
