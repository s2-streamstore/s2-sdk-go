package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

// S2Error is implemented by every error the SDK returns (spec E1). To check
// for one kind of error, use errors.As with its pointer type, such as
// *ServerError or *TimeoutError. To check for any SDK error, use errors.As
// with a variable of type S2Error.
type S2Error interface {
	error
	// IsRetryable reports whether repeating the request may succeed. Whether
	// repeating it is safe is HasNoSideEffects (spec E4).
	IsRetryable() bool
	// HasNoSideEffects reports whether the failed operation certainly had no
	// side effects (spec E4).
	HasNoSideEffects() bool
	// RootCause returns the error inside any wrapper errors, or the error
	// itself (spec E5c).
	RootCause() S2Error
	s2Error()
}

// ServerError is a non-2xx response, or a session's terminal error (spec E2).
// Status and Code are the programmatic contract: Code is empty unless the
// body was the API's error object. Message is for people and must not be
// parsed.
type ServerError struct {
	Message string
	Code    string
	Status  int

	// retryAfter is the server's retry-after-ms hint, or zero if absent.
	retryAfter time.Duration
}

type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorCodeInfo struct {
	status        int
	retryable     bool
	noSideEffects bool
}

// Canonical server error codes; mirrors s2-specs/s2/v1/error-codes.json.
var errorCodes = map[string]errorCodeInfo{
	"access_token_not_found":   {404, false, true},
	"authn":                    {401, false, true},
	"bad_frame":                {400, false, true},
	"bad_header":               {400, false, true},
	"bad_json":                 {400, false, true},
	"bad_path":                 {400, false, true},
	"bad_proto":                {400, false, true},
	"bad_query":                {400, false, true},
	"basin_deletion_pending":   {409, false, true},
	"basin_not_found":          {404, false, true},
	"client_hangup":            {499, false, false},
	"decryption_failed":        {400, false, true},
	"hot_server":               {502, true, true},
	"invalid":                  {422, false, true},
	"network_policy_denied":    {403, false, true},
	"network_policy_in_use":    {409, false, true},
	"network_policy_not_found": {404, false, true},
	"not_implemented":          {501, false, true},
	"other":                    {500, true, false},
	"permission_denied":        {403, false, true},
	"quota_exhausted":          {403, false, true},
	"rate_limited":             {429, true, true},
	"request_timeout":          {408, true, false},
	"resource_already_exists":  {409, false, true},
	"server_draining":          {503, true, true},
	"storage":                  {500, true, false},
	"stream_deletion_pending":  {409, false, true},
	"stream_not_found":         {404, false, true},
	"transaction_conflict":     {409, true, true},
	"unavailable":              {503, true, false},
	"upstream_timeout":         {504, true, false},
}

func isRetryableStatus(status int) bool {
	switch status {
	case 408, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// ValidationError reports input that failed validation, before any request
// was sent (spec E3).
type ValidationError struct {
	Message string
}

func newValidationError(message string) *ValidationError {
	return &ValidationError{Message: message}
}

func (e *ValidationError) Error() string {
	return e.Message
}

// IsRetryable is always false: the same input fails again.
func (e *ValidationError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is always true: nothing was sent.
func (e *ValidationError) HasNoSideEffects() bool {
	return true
}

// TimeoutError reports that a request, an append session's ack, or a read
// session's next message took longer than its timeout (spec T7b, T7c, T7d).
type TimeoutError struct {
	Message string
}

func (e *TimeoutError) Error() string {
	return e.Message
}

// IsRetryable is always true: a later attempt may be faster.
func (e *TimeoutError) IsRetryable() bool {
	return true
}

// HasNoSideEffects is always false: the server may have acted on the request.
func (e *TimeoutError) HasNoSideEffects() bool {
	return false
}

// asRequestTimeout reports whether a unary request failed because the HTTP
// client's Timeout expired (spec T7b). net/http reports that, while waiting
// for the response or reading its body, as an error matching
// context.DeadlineExceeded. So does the caller's own deadline, which is
// excluded, and a dial timeout, which is a connect failure (T7a).
func asRequestTimeout(ctx context.Context, err error) (*TimeoutError, bool) {
	if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || isConnectError(err) {
		return nil, false
	}
	// A proxy dial wraps the dial error in an OpError of its own.
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "proxyconnect" {
		return nil, false
	}
	return &TimeoutError{Message: fmt.Sprintf("request timed out: %v", err)}, true
}

// ProtocolError reports a response or session message that could not be
// decoded, was malformed, or failed an SDK check (spec E3).
type ProtocolError struct {
	Message string
}

func (e *ProtocolError) Error() string {
	return e.Message
}

// IsRetryable is always false: the server sent something the SDK cannot use.
func (e *ProtocolError) IsRetryable() bool {
	return false
}

// HasNoSideEffects is always false: the request may have taken effect.
func (e *ProtocolError) HasNoSideEffects() bool {
	return false
}

func (e *ServerError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("S2 API error %s: %s (HTTP %d)", e.Code, e.Message, e.Status)
	}
	return fmt.Sprintf("S2 API error: %s (HTTP %d)", e.Message, e.Status)
}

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

	// Every 412 (append precondition failed) and 416 (read unwritten) response
	// guarantees no mutation occurred (spec E4e, E2).
	if e.Status == http.StatusPreconditionFailed || e.Status == http.StatusRequestedRangeNotSatisfiable {
		return true
	}

	info, ok := e.serverCode()
	return ok && info.noSideEffects
}

// serverCode returns the table entry for a server error's code. A code that
// arrives without its listed status does not apply (spec E4b).
func (e *ServerError) serverCode() (errorCodeInfo, bool) {
	info, ok := errorCodes[e.Code]
	return info, ok && info.status == e.Status
}

// IndefiniteAppendError reports an append whose final attempt failed with a
// definite error after an earlier attempt may have appended the batch, so the
// append may have taken effect (spec E5). FinalAttemptError returns that
// error. It is kept out of the Unwrap chain, so errors.As doesn't find a
// definite error behind an append that may have happened.
type IndefiniteAppendError struct {
	finalAttemptError S2Error
}

// FinalAttemptError returns the error the final attempt failed with.
func (e *IndefiniteAppendError) FinalAttemptError() S2Error {
	return e.finalAttemptError
}

func (e *IndefiniteAppendError) Error() string {
	return fmt.Sprintf("append may have taken effect in an earlier attempt; final attempt failed: %v", e.finalAttemptError)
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
// batch, and a read session won't deliver another record (spec E6).
type SessionClosedError struct {
	failure S2Error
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
	if e.failure != nil {
		return "session closed: " + e.failure.Error()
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

// hasNoSideEffects reports whether err guarantees that no append took effect
// across every attempt of the operation, not just the final one.
func hasNoSideEffects(err error) bool {
	var s2Err S2Error
	return errors.As(err, &s2Err) && s2Err.HasNoSideEffects()
}

// deleteResult treats the deleted resource's own not-found code as success:
// after a retry, the SDK cannot tell whether an earlier attempt deleted it
// (spec M4). Any other error, including another 404 or the code with another
// status, fails as usual.
func deleteResult(err error, notFoundCode string) error {
	var s2Err *ServerError
	if errors.As(err, &s2Err) && s2Err.Code == notFoundCode {
		if _, ok := s2Err.serverCode(); ok {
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
// not match (spec E2a). It is also a *ServerError.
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
// token did not match (spec E2a). It is also a *ServerError.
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
// stream's tail (spec E2b). It is also a *ServerError.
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
	trimmed := bytes.TrimSpace(body)
	// Spec E2: a body that is not valid UTF-8 carries no payload or code.
	if !utf8.Valid(trimmed) {
		trimmed = nil
	}

	if status == http.StatusPreconditionFailed && len(trimmed) > 0 {
		var payload struct {
			SeqNumMismatch       *uint64 `json:"seq_num_mismatch"`
			FencingTokenMismatch *string `json:"fencing_token_mismatch"`
		}
		if json.Unmarshal(trimmed, &payload) == nil {
			if payload.SeqNumMismatch != nil {
				return newSeqNumMismatchError(status, string(trimmed), *payload.SeqNumMismatch)
			}
			if payload.FencingTokenMismatch != nil {
				return newFencingTokenMismatchError(status, string(trimmed), *payload.FencingTokenMismatch)
			}
		}
	}

	// A 416 without a tail is a plain server error: callers rely on Tail
	// to reposition, so it must never be fabricated.
	if status == http.StatusRequestedRangeNotSatisfiable && len(trimmed) > 0 {
		var payload struct {
			Tail *struct {
				SeqNum    *uint64 `json:"seq_num"`
				Timestamp *uint64 `json:"timestamp"`
			} `json:"tail"`
		}
		if json.Unmarshal(trimmed, &payload) == nil && payload.Tail != nil && payload.Tail.SeqNum != nil && payload.Tail.Timestamp != nil {
			return newReadUnwrittenError(status, string(trimmed), StreamPosition{
				SeqNum:    *payload.Tail.SeqNum,
				Timestamp: *payload.Tail.Timestamp,
			})
		}
	}

	if len(trimmed) > 0 && utf8.Valid(trimmed) {
		var apiErr ErrorInfo
		if json.Unmarshal(trimmed, &apiErr) == nil && apiErr.Message != "" {
			return &ServerError{
				Message: apiErr.Message,
				Code:    apiErr.Code,
				Status:  status,
			}
		}
		return &ServerError{
			Message: string(trimmed),
			Status:  status,
		}
	}

	return &ServerError{
		Message: statusFallbackMessage(status),
		Status:  status,
	}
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

// AbortedError reports that a call was canceled or a session was aborted
// (spec E3, T8). In Go both happen by canceling a context, and that context's
// error is in the Unwrap chain, so errors.Is(err, context.Canceled) holds.
type AbortedError struct {
	Message       string
	cause         error
	noSideEffects bool
}

func newAbortedError(cause error) *AbortedError {
	return &AbortedError{Message: fmt.Sprintf("aborted: %v", cause), cause: cause}
}

func (e *AbortedError) Error() string {
	return e.Message
}

// Unwrap returns the context's error.
func (e *AbortedError) Unwrap() error {
	return e.cause
}

// IsRetryable is always false: the caller asked to stop.
func (e *AbortedError) IsRetryable() bool {
	return false
}

// HasNoSideEffects reports whether the aborted call certainly had no side
// effects, as for a canceled submit, which accepts nothing (spec A4c).
func (e *AbortedError) HasNoSideEffects() bool {
	return e.noSideEffects
}

// newAbortedSubmitError reports a canceled submit, which accepts nothing
// (spec A4c).
func newAbortedSubmitError(cause error) *AbortedError {
	aborted := newAbortedError(cause)
	aborted.noSideEffects = true
	return aborted
}

// abortedOnCancel returns err as an AbortedError if it is a context's error,
// and any other error as is.
func abortedOnCancel(err error) error {
	var s2Err S2Error
	if err == nil || errors.As(err, &s2Err) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return newAbortedError(err)
	}
	return err
}

// ConnectError reports that a connection could not be established, or that
// the connection timeout elapsed (spec E3, T7a). Nothing was sent.
type ConnectError struct {
	Message string
	cause   error
}

func (e *ConnectError) Error() string {
	return e.Message
}

// Unwrap returns the dial, proxy, or TLS error.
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
// response that ended before it was complete (spec E3, T9).
type ConnectionLostError struct {
	Message string
	cause   error
}

func (e *ConnectionLostError) Error() string {
	return e.Message
}

// Unwrap returns the transport error, if any.
func (e *ConnectionLostError) Unwrap() error {
	return e.cause
}

// IsRetryable is always true: a new connection may succeed.
func (e *ConnectionLostError) IsRetryable() bool {
	return true
}

// HasNoSideEffects is false: the server may have processed the request.
func (e *ConnectionLostError) HasNoSideEffects() bool {
	return false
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

// transportError classifies an error from sending a request or waiting for
// its response. An error the SDK already classified, such as a ConnectError
// from its dialer or a ValidationError from its round tripper, is returned as
// is; net/http wraps it in a *url.Error.
func transportError(err error, context string) error {
	var classified S2Error
	if errors.As(err, &classified) {
		return classified
	}
	if isConnectError(err) {
		return &ConnectError{Message: fmt.Sprintf("failed to connect during %s: %v", context, err), cause: err}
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
func (e *ProtocolError) RootCause() S2Error             { return e }
func (e *TimeoutError) RootCause() S2Error              { return e }
func (e *ConnectError) RootCause() S2Error              { return e }
func (e *ConnectionLostError) RootCause() S2Error       { return e }
func (e *AbortedError) RootCause() S2Error              { return e }

func (*ServerError) s2Error()           {}
func (*ValidationError) s2Error()       {}
func (*ProtocolError) s2Error()         {}
func (*TimeoutError) s2Error()          {}
func (*ConnectError) s2Error()          {}
func (*ConnectionLostError) s2Error()   {}
func (*AbortedError) s2Error()          {}
func (*IndefiniteAppendError) s2Error() {}
func (*SessionClosedError) s2Error()    {}
