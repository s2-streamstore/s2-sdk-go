package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http2"
)

// S2Error is implemented by every error the SDK returns. To check
// for one kind of error, use errors.As with its pointer type, such as
// *ServerError or *TimeoutError. To check for any SDK error, use errors.As
// with a variable of type S2Error.
type S2Error interface {
	error
	// IsRetryable reports whether repeating the request may succeed. Whether
	// repeating it is safe is HasNoSideEffects.
	IsRetryable() bool
	// HasNoSideEffects reports whether the failed operation certainly had no
	// side effects.
	HasNoSideEffects() bool
	// RootCause returns the error inside any wrapper errors, or the error
	// itself.
	RootCause() S2Error
	// callContext and withContext read and set the call the error came from
	// (spec E7).
	callContext() errorContext
	withContext(c errorContext) S2Error
}

// ServerError is a non-2xx response, or a session's terminal error.
// Status and Code are the programmatic contract: Code is empty unless the
// body was the API's error object. Compare codes with KnownCode and the
// ErrorCode constants. Message is for people and must not be parsed.
type ServerError struct {
	// Message for people: the server's, or the status code if the response
	// had none.
	Message string
	// Error code from the server, or empty.
	Code string
	// HTTP status.
	Status int

	call errorContext

	// retryAfter is the response's retry-after-ms delay, already capped,
	// or zero if the header was absent or ignored (see parseRetryAfter).
	retryAfter time.Duration
}

type errorCodeInfo struct {
	status        int
	retryable     bool
	noSideEffects bool
}

// ErrorCode is a server error code from the API's error object. KnownCode
// returns a ServerError's code only when this SDK recognizes it and it arrived
// with its listed HTTP status. Newer servers may send codes not listed here.
type ErrorCode string

// Server error codes, as listed in the API's error-codes.json.
const (
	// The referenced access token does not exist (HTTP 404).
	ErrorCodeAccessTokenNotFound ErrorCode = "access_token_not_found"
	// Authentication failed: access token is missing, invalid, expired, or revoked (HTTP 401).
	ErrorCodeAuthn ErrorCode = "authn"
	// An S2S session frame was malformed or exceeded wire limits (HTTP 400).
	ErrorCodeBadFrame ErrorCode = "bad_frame"
	// A request HTTP header was missing, malformed, or invalid for the request (HTTP 400).
	ErrorCodeBadHeader ErrorCode = "bad_header"
	// A JSON request body could not be parsed (HTTP 400).
	ErrorCodeBadJSON ErrorCode = "bad_json"
	// The request URL path was malformed (HTTP 400).
	ErrorCodeBadPath ErrorCode = "bad_path"
	// A Protobuf request body could not be decoded (HTTP 400).
	ErrorCodeBadProto ErrorCode = "bad_proto"
	// A query string parameter was malformed (HTTP 400).
	ErrorCodeBadQuery ErrorCode = "bad_query"
	// The basin is currently being deleted (HTTP 409).
	ErrorCodeBasinDeletionPending ErrorCode = "basin_deletion_pending"
	// The basin export's current state does not allow the request (HTTP 409).
	ErrorCodeBasinExportConflict ErrorCode = "basin_export_conflict"
	// The basin has an incomplete import that must be finished or cleaned up first (HTTP 409).
	ErrorCodeBasinImportPending ErrorCode = "basin_import_pending"
	// The referenced basin does not exist or is not accessible to the caller's account (HTTP 404).
	ErrorCodeBasinNotFound ErrorCode = "basin_not_found"
	// The client disconnected or aborted the request before handling completed (HTTP 499).
	ErrorCodeClientHangup ErrorCode = "client_hangup"
	// The server could not decrypt records with the supplied encryption key (HTTP 400).
	ErrorCodeDecryptionFailed ErrorCode = "decryption_failed"
	// The referenced basin export does not exist (HTTP 404).
	ErrorCodeExportNotFound ErrorCode = "export_not_found"
	// The server instance is overloaded and shedding load; retry on a new connection (HTTP 502).
	ErrorCodeHotServer ErrorCode = "hot_server"
	// The request had invalid arguments, configuration, or violated a constraint (HTTP 422).
	ErrorCodeInvalid ErrorCode = "invalid"
	// The request was blocked by the access token's network policy (HTTP 403).
	ErrorCodeNetworkPolicyDenied ErrorCode = "network_policy_denied"
	// The network policy cannot be deleted while still bound to access tokens (HTTP 409).
	ErrorCodeNetworkPolicyInUse ErrorCode = "network_policy_in_use"
	// The referenced network policy does not exist (HTTP 404).
	ErrorCodeNetworkPolicyNotFound ErrorCode = "network_policy_not_found"
	// The requested endpoint or capability is not implemented (HTTP 501).
	ErrorCodeNotImplemented ErrorCode = "not_implemented"
	// An unspecified internal server error occurred (HTTP 500).
	ErrorCodeOther ErrorCode = "other"
	// Not authorized for this operation or resource, or the account is restricted (HTTP 403).
	ErrorCodePermissionDenied ErrorCode = "permission_denied"
	// An account or resource quota has been exhausted (HTTP 403).
	ErrorCodeQuotaExhausted ErrorCode = "quota_exhausted"
	// The request was throttled due to rate limiting (HTTP 429).
	ErrorCodeRateLimited ErrorCode = "rate_limited"
	// The server timed out while receiving the request body from the client (HTTP 408).
	ErrorCodeRequestTimeout ErrorCode = "request_timeout"
	// A resource with the same identifier already exists (HTTP 409).
	ErrorCodeResourceAlreadyExists ErrorCode = "resource_already_exists"
	// The server instance is draining for shutdown; reconnect on a new connection (HTTP 503).
	ErrorCodeServerDraining ErrorCode = "server_draining"
	// An error occurred in the underlying storage backend (HTTP 500).
	ErrorCodeStorage ErrorCode = "storage"
	// The stream is currently being deleted (HTTP 409).
	ErrorCodeStreamDeletionPending ErrorCode = "stream_deletion_pending"
	// The referenced stream does not exist (HTTP 404).
	ErrorCodeStreamNotFound ErrorCode = "stream_not_found"
	// A concurrent operation conflicted with this request; retrying may succeed (HTTP 409).
	ErrorCodeTransactionConflict ErrorCode = "transaction_conflict"
	// The service is temporarily unavailable or busy (HTTP 503).
	ErrorCodeUnavailable ErrorCode = "unavailable"
	// The request was not processed due to a temporary server condition and had no side effects (HTTP 503).
	ErrorCodeUnprocessed ErrorCode = "unprocessed"
	// The server timed out waiting for internal or upstream processing to complete (HTTP 504).
	ErrorCodeUpstreamTimeout ErrorCode = "upstream_timeout"
)

// errorCodes holds what each code means; it mirrors
// s2-specs/s2/v1/error-codes.json.
var errorCodes = map[ErrorCode]errorCodeInfo{
	ErrorCodeAccessTokenNotFound:   {404, false, true},
	ErrorCodeAuthn:                 {401, false, true},
	ErrorCodeBadFrame:              {400, false, true},
	ErrorCodeBadHeader:             {400, false, true},
	ErrorCodeBadJSON:               {400, false, true},
	ErrorCodeBadPath:               {400, false, true},
	ErrorCodeBadProto:              {400, false, true},
	ErrorCodeBadQuery:              {400, false, true},
	ErrorCodeBasinDeletionPending:  {409, false, true},
	ErrorCodeBasinExportConflict:   {409, false, true},
	ErrorCodeBasinImportPending:    {409, false, true},
	ErrorCodeBasinNotFound:         {404, false, true},
	ErrorCodeClientHangup:          {499, false, false},
	ErrorCodeDecryptionFailed:      {400, false, true},
	ErrorCodeExportNotFound:        {404, false, true},
	ErrorCodeHotServer:             {502, true, true},
	ErrorCodeInvalid:               {422, false, true},
	ErrorCodeNetworkPolicyDenied:   {403, false, true},
	ErrorCodeNetworkPolicyInUse:    {409, false, true},
	ErrorCodeNetworkPolicyNotFound: {404, false, true},
	ErrorCodeNotImplemented:        {501, false, true},
	ErrorCodeOther:                 {500, true, false},
	ErrorCodePermissionDenied:      {403, false, true},
	ErrorCodeQuotaExhausted:        {403, false, true},
	ErrorCodeRateLimited:           {429, true, true},
	ErrorCodeRequestTimeout:        {408, true, false},
	ErrorCodeResourceAlreadyExists: {409, false, true},
	ErrorCodeServerDraining:        {503, true, true},
	ErrorCodeStorage:               {500, true, false},
	ErrorCodeStreamDeletionPending: {409, false, true},
	ErrorCodeStreamNotFound:        {404, false, true},
	ErrorCodeTransactionConflict:   {409, true, true},
	ErrorCodeUnavailable:           {503, true, false},
	ErrorCodeUnprocessed:           {503, true, true},
	ErrorCodeUpstreamTimeout:       {504, true, false},
}

func isRetryableStatus(status int) bool {
	switch status {
	case 408, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// ValidationError reports input that failed validation, before any request
// was sent.
type ValidationError struct {
	Message string
	call    errorContext
}

func newValidationError(message string) *ValidationError {
	return &ValidationError{Message: message}
}

func (e *ValidationError) Error() string {
	return e.call.format(e.Message)
}

// IsRetryable is always false: the same input fails again.
func (e *ValidationError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is always true: nothing was sent.
func (e *ValidationError) HasNoSideEffects() bool {
	return true
}

// ClientClosedError reports a call made after [Client.Close].
// Nothing was sent.
type ClientClosedError struct {
	Message string
	call    errorContext
}

func (e *ClientClosedError) Error() string {
	return e.call.format(e.Message)
}

// IsRetryable is always false: the client stays closed.
func (e *ClientClosedError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is always true: nothing was sent.
func (e *ClientClosedError) HasNoSideEffects() bool {
	return true
}

// TimeoutError reports that a request, an append session's ack, or a read
// session's next message took longer than its timeout.
type TimeoutError struct {
	Message string
	call    errorContext
}

func (e *TimeoutError) Error() string {
	return e.call.format(e.Message)
}

// IsRetryable is always true: a later attempt may be faster.
func (e *TimeoutError) IsRetryable() bool {
	return true
}

// HasNoSideEffects is false unless the call was read-only: the server may
// have acted on the request.
func (e *TimeoutError) HasNoSideEffects() bool {
	return e.call.op.readOnly || false
}

// asRequestTimeout reports whether a unary request failed because the HTTP
// client's Timeout expired (spec T7b). net/http reports that, while waiting
// for the response or reading its body, as an error matching
// context.DeadlineExceeded. So does the caller's own deadline, which is
// excluded, and a dial or TLS handshake timeout, which is a connect failure
// (T7a).
func asRequestTimeout(callerCtx, reqCtx context.Context, err error) (*TimeoutError, bool) {
	if callerCtx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || isConnectError(err) || failedConnecting(reqCtx) {
		return nil, false
	}
	return &TimeoutError{Message: fmt.Sprintf("request timed out: %v", err)}, true
}

// ProtocolError reports a response or session message that could not be
// decoded, was malformed, or failed an SDK check.
type ProtocolError struct {
	Message string
	call    errorContext
}

func (e *ProtocolError) Error() string {
	return e.call.format(e.Message)
}

// IsRetryable is always false: the server sent something the SDK cannot use.
func (e *ProtocolError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is false unless the call was read-only: the request may
// have taken effect.
func (e *ProtocolError) HasNoSideEffects() bool {
	return e.call.op.readOnly || false
}

func (e *ServerError) Error() string {
	if e.Code != "" {
		return e.call.format(fmt.Sprintf("S2 API error %s: %s (HTTP %d)", e.Code, e.Message, e.Status))
	}
	return e.call.format(fmt.Sprintf("S2 API error: %s (HTTP %d)", e.Message, e.Status))
}

// IsRetryable reports whether repeating the request may succeed. If Code is
// one the SDK knows and came with its expected HTTP status, Code decides.
// Otherwise Status decides: 408, 429, 500, 502, 503 and 504 are retryable.
func (e *ServerError) IsRetryable() bool {
	if e == nil {
		return false
	}

	if e.Status == 0 {
		return false
	}

	if info, ok := e.serverCode(); ok {
		return info.retryable
	}

	return isRetryableStatus(e.Status)
}

// HasNoSideEffects reports whether this error guarantees no mutation occurred.
func (e *ServerError) HasNoSideEffects() bool {
	if e == nil {
		return false
	}
	if e.call.op.readOnly {
		return true
	}

	// Every 412 (append precondition failed) response guarantees no mutation
	// occurred (spec E4e).
	if e.Status == http.StatusPreconditionFailed {
		return true
	}

	info, ok := e.serverCode()
	return ok && info.noSideEffects
}

// KnownCode returns the error's code if this SDK recognizes it and it arrived
// with the HTTP status listed for it. Otherwise it returns false, even if Code
// is set.
func (e *ServerError) KnownCode() (ErrorCode, bool) {
	if e == nil {
		return "", false
	}
	if _, ok := e.serverCode(); !ok {
		return "", false
	}
	return ErrorCode(e.Code), true
}

// serverCode returns the table entry for a server error's code. A code that
// arrives without its listed status does not apply (spec E4b).
func (e *ServerError) serverCode() (errorCodeInfo, bool) {
	info, ok := errorCodes[ErrorCode(e.Code)]
	return info, ok && info.status == e.Status
}

// IndefiniteAppendError reports an append whose final attempt failed with a
// definite error after an earlier attempt may have appended the batch, so the
// append may have taken effect. FinalAttemptError returns that
// error. It is kept out of the Unwrap chain, so errors.As doesn't find a
// definite error behind an append that may have happened.
type IndefiniteAppendError struct {
	finalAttemptError S2Error
	call              errorContext
}

// FinalAttemptError returns the error the final attempt failed with.
func (e *IndefiniteAppendError) FinalAttemptError() S2Error {
	return e.finalAttemptError
}

func (e *IndefiniteAppendError) Error() string {
	return e.call.format(e.detail(e.call))
}

func (e *IndefiniteAppendError) detail(c errorContext) string {
	return "append may have taken effect in an earlier attempt; final attempt failed: " + messageWithin(e.finalAttemptError, c)
}

// IsRetryable is the final attempt error's.
func (e *IndefiniteAppendError) IsRetryable() bool {
	return e.finalAttemptError.IsRetryable()
}

// HasNoSideEffects is always false: an earlier attempt may have appended.
func (e *IndefiniteAppendError) HasNoSideEffects() bool {
	return false
}

// RootCause returns the final attempt error's root cause.
func (e *IndefiniteAppendError) RootCause() S2Error {
	return e.finalAttemptError.RootCause()
}

// SessionClosedError reports that a session closed, or began closing, before
// handling a call, and never will: an append session won't append the
// batch, and a read session won't deliver another record.
type SessionClosedError struct {
	failure S2Error
	call    errorContext
}

// newSessionClosedError reports a closed session whose failure, if any, is
// failure.
func newSessionClosedError(failure error) *SessionClosedError {
	var closed *SessionClosedError
	if errors.As(failure, &closed) {
		return closed
	}
	var s2Err S2Error
	if errors.As(failure, &s2Err) {
		return &SessionClosedError{failure: s2Err}
	}
	return &SessionClosedError{}
}

// Failure returns the session's failure when this error was made, or nil if
// the session closed cleanly.
func (e *SessionClosedError) Failure() S2Error {
	return e.failure
}

func (e *SessionClosedError) Error() string {
	return e.call.format(e.detail(e.call))
}

func (e *SessionClosedError) detail(c errorContext) string {
	if e.failure != nil {
		return "session closed: " + messageWithin(e.failure, c)
	}
	return "session closed"
}

// IsRetryable is always false: the session won't handle the call.
func (e *SessionClosedError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is always true: the session didn't handle the call.
func (e *SessionClosedError) HasNoSideEffects() bool {
	return true
}

// RootCause returns the failure's root cause, or this error after a clean
// close.
func (e *SessionClosedError) RootCause() S2Error {
	if e.failure != nil {
		return e.failure.RootCause()
	}
	return e
}

func isSessionClosed(err error) bool {
	var closed *SessionClosedError
	return errors.As(err, &closed)
}

// hasNoSideEffects reports whether the S2Error in err has no side effects.
func hasNoSideEffects(err error) bool {
	var s2Err S2Error
	return errors.As(err, &s2Err) && s2Err.HasNoSideEffects()
}

// deleteResult treats the deleted resource's own not-found code as success:
// after a retry, the SDK cannot tell whether an earlier attempt deleted it
// (spec M4). Any other error, including another 404 or the code with another
// status, fails as usual.
func deleteResult(err error, notFoundCode ErrorCode) error {
	var s2Err *ServerError
	if errors.As(err, &s2Err) {
		if code, ok := s2Err.KnownCode(); ok && code == notFoundCode {
			return nil
		}
	}
	return err
}

// withPriorUncertainty wraps a definite final error when an earlier attempt may
// have taken effect. Indefinite errors, and a SessionClosedError, which
// reports a batch the session never handled, are returned unchanged (spec E5).
func withPriorUncertainty(err error, priorUncertainty bool) error {
	var s2Err S2Error
	if !priorUncertainty || !errors.As(err, &s2Err) || !s2Err.HasNoSideEffects() || isSessionClosed(err) {
		return err
	}
	return &IndefiniteAppendError{finalAttemptError: s2Err}
}

// SeqNumMismatchError is a 412 response to an append whose MatchSeqNum did
// not match. It is also a *ServerError.
type SeqNumMismatchError struct {
	*ServerError
	// AssignableSeqNum is the sequence number the stream will assign next.
	AssignableSeqNum uint64
}

func (e *SeqNumMismatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.ServerError
}

// Typed errors keep the body as their message and have no code (spec E2).
func newSeqNumMismatchError(status int, body string, assignableSeqNum uint64) *SeqNumMismatchError {
	return &SeqNumMismatchError{
		ServerError: &ServerError{
			Message: body,
			Status:  status,
		},
		AssignableSeqNum: assignableSeqNum,
	}
}

// FencingTokenMismatchError is a 412 response to an append whose fencing
// token did not match. It is also a *ServerError.
type FencingTokenMismatchError struct {
	*ServerError
	// CurrentFencingToken is the stream's current fencing token.
	CurrentFencingToken string
}

func newFencingTokenMismatchError(status int, body string, currentToken string) *FencingTokenMismatchError {
	return &FencingTokenMismatchError{
		ServerError: &ServerError{
			Message: body,
			Status:  status,
		},
		CurrentFencingToken: currentToken,
	}
}

func (e *FencingTokenMismatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.ServerError
}

// ReadUnwrittenError is a 416 response to a read that started past the
// stream's tail. It is also a *ServerError.
type ReadUnwrittenError struct {
	*ServerError
	// Tail is the stream's tail.
	Tail StreamPosition
}

func newReadUnwrittenError(status int, body string, tail StreamPosition) *ReadUnwrittenError {
	return &ReadUnwrittenError{
		ServerError: &ServerError{
			Message: body,
			Status:  status,
		},
		Tail: tail,
	}
}

func (e *ReadUnwrittenError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.ServerError
}

func decodeAPIError(status int, body []byte) error {
	// Spec E2: an empty or non-UTF-8 body carries no payload or code.
	if len(body) == 0 || !utf8.Valid(body) {
		return &ServerError{
			Message: statusFallbackMessage(status),
			Status:  status,
		}
	}
	message := string(body)
	var fields map[string]json.RawMessage
	isObject := json.Unmarshal(body, &fields) == nil

	if status == http.StatusPreconditionFailed && isObject {
		if err := decodeAppendConditionFailed(status, message, fields); err != nil {
			return err
		}
	}

	// A 416 without a tail is a plain server error: callers rely on Tail
	// to reposition, so it must never be fabricated (spec E2b).
	if status == http.StatusRequestedRangeNotSatisfiable && isObject {
		if tail, ok := decodeTailObject(fields["tail"]); ok {
			return newReadUnwrittenError(status, message, tail)
		}
	}

	// The API's error object has a string code and a string message.
	if isObject {
		code, hasCode := jsonString(fields["code"])
		errMessage, hasMessage := jsonString(fields["message"])
		if hasCode && hasMessage {
			return &ServerError{
				Message: errMessage,
				Code:    code,
				Status:  status,
			}
		}
	}
	return &ServerError{
		Message: message,
		Status:  status,
	}
}

// decodeAppendConditionFailed returns the typed error for a 412 body that
// sets exactly one condition, or nil.
func decodeAppendConditionFailed(status int, message string, fields map[string]json.RawMessage) error {
	seqNum, hasSeqNum := nonNullJSON(fields["seq_num_mismatch"])
	token, hasToken := nonNullJSON(fields["fencing_token_mismatch"])
	switch {
	case hasSeqNum && !hasToken:
		var v uint64
		if json.Unmarshal(seqNum, &v) == nil {
			return newSeqNumMismatchError(status, message, v)
		}
	case hasToken && !hasSeqNum:
		if v, ok := jsonString(token); ok {
			return newFencingTokenMismatchError(status, message, v)
		}
	}
	return nil
}

// decodeTailObject decodes a JSON object with exact required uint64 fields
// "seq_num" and "timestamp".
func decodeTailObject(raw json.RawMessage) (StreamPosition, bool) {
	raw, ok := nonNullJSON(raw)
	if !ok {
		return StreamPosition{}, false
	}
	var tailFields map[string]json.RawMessage
	if json.Unmarshal(raw, &tailFields) != nil {
		return StreamPosition{}, false
	}
	seqRaw, hasSeq := nonNullJSON(tailFields["seq_num"])
	tsRaw, hasTS := nonNullJSON(tailFields["timestamp"])
	if !hasSeq || !hasTS {
		return StreamPosition{}, false
	}
	var seqNum, timestamp uint64
	if json.Unmarshal(seqRaw, &seqNum) != nil || json.Unmarshal(tsRaw, &timestamp) != nil {
		return StreamPosition{}, false
	}
	return StreamPosition{SeqNum: seqNum, Timestamp: timestamp}, true
}

func nonNullJSON(raw json.RawMessage) (json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	return raw, len(raw) > 0 && !bytes.Equal(raw, jsonNull)
}

// jsonString decodes raw if it is a JSON string.
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	return s, json.Unmarshal(raw, &s) == nil
}

// statusFallbackMessage is the message for an empty or non-UTF-8 error body:
// the decimal HTTP status (spec E2).
func statusFallbackMessage(status int) string {
	return strconv.Itoa(status)
}

// newBodyReadError reports a non-2xx response whose body could not be read.
// It is still that server error, with the decimal status as its message
// (spec E2, T7).
func newBodyReadError(status int) *ServerError {
	return &ServerError{
		Message: statusFallbackMessage(status),
		Status:  status,
	}
}

// AbortedError reports that a call was canceled or a session was aborted.
// Canceling a context does this, and that context's error is in the Unwrap
// chain, so errors.Is(err, context.Canceled) holds. [Client.Close] also
// aborts calls and sessions in progress, with an AbortedError that wraps no
// error.
type AbortedError struct {
	Message       string
	cause         error
	noSideEffects bool
	call          errorContext
}

// newAbortedError reports an abort. cause is the context's error, or nil when
// the client closed (spec C12).
func newAbortedError(cause error) *AbortedError {
	if cause == nil {
		return &AbortedError{Message: "aborted: client closed"}
	}
	return &AbortedError{Message: fmt.Sprintf("aborted: %v", cause), cause: cause}
}

func (e *AbortedError) Error() string {
	return e.call.format(e.Message)
}

// Unwrap returns the context's error, or nil when the client closed.
func (e *AbortedError) Unwrap() error {
	return e.cause
}

// IsRetryable is always false: the caller asked to stop.
func (e *AbortedError) IsRetryable() bool {
	return false
}

// HasNoSideEffects reports whether the aborted call certainly had no side
// effects, as for a canceled submit, which accepts nothing.
func (e *AbortedError) HasNoSideEffects() bool {
	return e.call.op.readOnly || e.noSideEffects
}

// newAbortedSubmitError reports a canceled submit, which accepts nothing
// (spec A4c).
func newAbortedSubmitError(cause error) *AbortedError {
	aborted := newAbortedError(cause)
	aborted.noSideEffects = true
	return aborted
}

// ConnectError reports that a connection could not be established, or that
// the connection timeout elapsed. Nothing was sent.
type ConnectError struct {
	Message string
	cause   error
	call    errorContext
}

func (e *ConnectError) Error() string {
	return e.call.format(e.Message)
}

// Unwrap returns the dial or TLS error.
func (e *ConnectError) Unwrap() error {
	return e.cause
}

// IsRetryable is always true: a later attempt may connect.
func (e *ConnectError) IsRetryable() bool {
	return true
}

// HasNoSideEffects is always true: no request was sent.
func (e *ConnectError) HasNoSideEffects() bool {
	return true
}

// ConnectionLostError reports a request or connection that broke, or a
// response that ended before it was complete.
type ConnectionLostError struct {
	Message string
	cause   error
	call    errorContext
	// unsent is set when the request could not have been processed by the
	// server, such as a pre-send connection failure, REFUSED_STREAM, or an
	// append session with no batch in flight.
	unsent bool
}

func (e *ConnectionLostError) Error() string {
	return e.call.format(e.Message)
}

// Unwrap returns the transport error, if any.
func (e *ConnectionLostError) Unwrap() error {
	return e.cause
}

// IsRetryable is always true: a new connection may succeed.
func (e *ConnectionLostError) IsRetryable() bool {
	return true
}

// HasNoSideEffects is false unless the call was read-only, the request was
// rejected before the server could act on it, or an append session had no
// batch in flight: otherwise the server may have processed the request.
func (e *ConnectionLostError) HasNoSideEffects() bool {
	return e.call.op.readOnly || e.unsent
}

// makeConnectionLostError reports a request, connection, or response that
// broke during context.
func makeConnectionLostError(err error, context string) *ConnectionLostError {
	message := "connection lost during " + context
	if err != nil {
		message = fmt.Sprintf("%s: %v", message, err)
	}
	return &ConnectionLostError{Message: message, cause: err}
}

// isRefusedStreamError reports whether the peer rejected an HTTP/2 stream with
// REFUSED_STREAM before processing any of the request (RFC 9113 §8.7; spec
// Terms, E3). Both golang.org/x/net/http2 and stdlib net/http's internal
// StreamError match http2.StreamError via errors.As without inspecting error
// message text.
func isRefusedStreamError(err error) bool {
	var streamErr http2.StreamError
	if errors.As(err, &streamErr) && streamErr.Code == http2.ErrCodeRefusedStream {
		return true
	}
	var streamErrPtr *http2.StreamError
	return errors.As(err, &streamErrPtr) && streamErrPtr != nil && streamErrPtr.Code == http2.ErrCodeRefusedStream
}

// transportError classifies an error from sending a request with reqCtx or
// waiting for its response. An error the SDK already classified, such as a
// ConnectError from its dialer or a ValidationError from its round tripper, is
// returned as is; net/http wraps it in a *url.Error. A request that failed
// while waiting for its first connection sent nothing, so its error is a
// ConnectError (spec E3).
func transportError(reqCtx context.Context, err error, context string) error {
	var classified S2Error
	if errors.As(err, &classified) {
		return classified
	}
	if isConnectError(err) || failedConnecting(reqCtx) {
		return &ConnectError{Message: fmt.Sprintf("failed to connect during %s: %v", context, err), cause: err}
	}
	if isRefusedStreamError(err) {
		return &ConnectionLostError{Message: fmt.Sprintf("connection lost during %s: %v", context, err), cause: err, unsent: true}
	}
	return makeConnectionLostError(err, context)
}

// makeProtocolError reports a response or session message that violates the
// protocol.
func makeProtocolError(err error, context string) *ProtocolError {
	return &ProtocolError{
		Message: fmt.Sprintf("Protocol error during %s: %s", context, err.Error()),
	}
}

func (e *ServerError) RootCause() S2Error               { return e }
func (e *SeqNumMismatchError) RootCause() S2Error       { return e }
func (e *FencingTokenMismatchError) RootCause() S2Error { return e }
func (e *ReadUnwrittenError) RootCause() S2Error        { return e }
func (e *ValidationError) RootCause() S2Error           { return e }
func (e *ClientClosedError) RootCause() S2Error         { return e }
func (e *ProtocolError) RootCause() S2Error             { return e }
func (e *TimeoutError) RootCause() S2Error              { return e }
func (e *ConnectError) RootCause() S2Error              { return e }
func (e *ConnectionLostError) RootCause() S2Error       { return e }
func (e *AbortedError) RootCause() S2Error              { return e }

func (e *ServerError) callContext() errorContext           { return e.call }
func (e *ValidationError) callContext() errorContext       { return e.call }
func (e *ClientClosedError) callContext() errorContext     { return e.call }
func (e *ProtocolError) callContext() errorContext         { return e.call }
func (e *TimeoutError) callContext() errorContext          { return e.call }
func (e *ConnectError) callContext() errorContext          { return e.call }
func (e *ConnectionLostError) callContext() errorContext   { return e.call }
func (e *AbortedError) callContext() errorContext          { return e.call }
func (e *IndefiniteAppendError) callContext() errorContext { return e.call }
func (e *SessionClosedError) callContext() errorContext    { return e.call }

func (e *ServerError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *SeqNumMismatchError) withContext(c errorContext) S2Error {
	cp := *e
	cp.ServerError = e.ServerError.withContext(c).(*ServerError)
	return &cp
}

func (e *FencingTokenMismatchError) withContext(c errorContext) S2Error {
	cp := *e
	cp.ServerError = e.ServerError.withContext(c).(*ServerError)
	return &cp
}

func (e *ReadUnwrittenError) withContext(c errorContext) S2Error {
	cp := *e
	cp.ServerError = e.ServerError.withContext(c).(*ServerError)
	return &cp
}

func (e *ValidationError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *ClientClosedError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *ProtocolError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *TimeoutError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *ConnectError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *ConnectionLostError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

func (e *AbortedError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

// withContext names the call on the final attempt error too, so it names
// the call when read through FinalAttemptError or RootCause (spec E7).
func (e *IndefiniteAppendError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	if e.finalAttemptError.callContext().op.operation == "" {
		cp.finalAttemptError = e.finalAttemptError.withContext(c)
	}
	return &cp
}

func (e *SessionClosedError) withContext(c errorContext) S2Error {
	cp := *e
	cp.call = c
	return &cp
}

// opScope is a call: its operation, the basin and stream it acts on, and
// whether it is read-only.
type opScope struct {
	operation string
	basin     string
	stream    string
	readOnly  bool
	// life is the client the call runs on, or nil in tests that build
	// handles without one.
	life *clientLifecycle
}

// on binds the call to c, so it fails once c is closed (spec C12).
func (op opScope) on(c *Client) opScope {
	if c != nil {
		op.life = c.life
	}
	return op
}

func accountOp(operation string, readOnly bool) opScope {
	return opScope{operation: operation, readOnly: readOnly}
}

func basinOp(operation string, basin BasinName, readOnly bool) opScope {
	return opScope{operation: operation, basin: string(basin), readOnly: readOnly}
}

func streamOp(operation string, basin BasinName, stream StreamName, readOnly bool) opScope {
	return opScope{operation: operation, basin: string(basin), stream: string(stream), readOnly: readOnly}
}

// errorContext is the call an error came from. Every error from a read-only
// call has no side effects (spec Terms).
type errorContext struct {
	op opScope
	// attempts is how many attempts the call made in its retry budget.
	attempts int
}

// wrapperError is an error that wraps another. Its detail is its message
// without its call, for an error from call c.
type wrapperError interface {
	detail(c errorContext) string
}

// messageWithin returns err's message for an error from call c. If err comes
// from the same call, its message leaves out the operation, basin and stream
// that c's message already names, keeping any attempts c doesn't name.
func messageWithin(err S2Error, c errorContext) string {
	inner := err.callContext()
	if inner.op.operation != c.op.operation || inner.op.basin != c.op.basin || inner.op.stream != c.op.stream {
		return err.Error()
	}
	prefix := ""
	if inner.attempts > 1 && inner.attempts != c.attempts {
		prefix = fmt.Sprintf("after %d attempts: ", inner.attempts)
		c.attempts = inner.attempts
	}
	if wrapper, ok := err.(wrapperError); ok {
		return prefix + wrapper.detail(c)
	}
	return prefix + err.withContext(errorContext{}).Error()
}

// format prefixes detail with the operation, the basin and stream, and the
// attempts if more than one (spec E7).
func (c errorContext) format(detail string) string {
	if c.op.operation == "" {
		return detail
	}
	var b strings.Builder
	b.WriteString(c.op.operation)
	switch {
	case c.op.basin != "" && c.op.stream != "":
		fmt.Fprintf(&b, " (basin=%s, stream=%s)", c.op.basin, c.op.stream)
	case c.op.basin != "":
		fmt.Fprintf(&b, " (basin=%s)", c.op.basin)
	case c.op.stream != "":
		fmt.Fprintf(&b, " (stream=%s)", c.op.stream)
	}
	if c.attempts > 1 {
		fmt.Fprintf(&b, " after %d attempts", c.attempts)
	}
	b.WriteString(": ")
	b.WriteString(detail)
	return b.String()
}

// attemptsOf returns how many attempts the call that err came from made.
func attemptsOf(err error) int {
	var s2Err S2Error
	if errors.As(err, &s2Err) {
		return s2Err.callContext().attempts
	}
	return 0
}

// fail returns the S2Error in err as a copy that names this call, made the
// given number of attempts. An error that already names a call keeps it, and
// the original is never changed, since other calls may share it.
func (op opScope) fail(err error, attempts int) error {
	var s2Err S2Error
	if op.operation == "" || !errors.As(err, &s2Err) {
		return err
	}
	if s2Err.callContext().op.operation != "" {
		return s2Err
	}
	return s2Err.withContext(errorContext{op: op, attempts: attempts})
}
