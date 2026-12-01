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

// Sentinel errors for SDK-originated errors.
// Use errors.Is() to check for these conditions.
var (
	// ErrSessionClosed is returned when an operation is attempted on a closed session.
	ErrSessionClosed = errors.New("session closed")

	// ErrMaxAttemptsExhausted is returned when all retry attempts have been exhausted.
	ErrMaxAttemptsExhausted = errors.New("max attempts exhausted")
)

type S2Error struct {
	Message string
	Code    string
	Status  int
	Origin  string // "server" or "network"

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

// classifiedError is an error that reports whether retrying may succeed and
// whether the failed attempt certainly had no side effects (spec E4).
type classifiedError interface {
	error
	IsRetryable() bool
	HasNoSideEffects() bool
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

func (e *S2Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("S2 API error %s: %s (HTTP %d)", e.Code, e.Message, e.Status)
	}
	return fmt.Sprintf("S2 API error: %s (HTTP %d)", e.Message, e.Status)
}

func (e *S2Error) IsRetryable() bool {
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
func (e *S2Error) HasNoSideEffects() bool {
	if e == nil {
		return false
	}

	if e.Origin != "server" {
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
func (e *S2Error) serverCode() (errorCodeInfo, bool) {
	if e.Origin != "server" {
		return errorCodeInfo{}, false
	}
	info, ok := errorCodes[e.Code]
	return info, ok && info.status == e.Status
}

func (e *S2Error) IsNetworkError() bool {
	return e != nil && e.Origin == "network"
}

// AppendIndefiniteFailureError is returned when the final append attempt failed
// definitively, but an earlier attempt may have taken effect, so the entire
// append operation is indefinite.
//
// FinalAttemptError describes why retries stopped. It is deliberately not
// returned by Unwrap: errors.As would then find that definite error, and the
// append would look safe to retry (spec E5b).
type AppendIndefiniteFailureError struct {
	FinalAttemptError error
}

func (e *AppendIndefiniteFailureError) Error() string {
	return fmt.Sprintf("append may have taken effect in an earlier attempt; final attempt failed: %v", e.FinalAttemptError)
}

// HasNoSideEffects reports whether err guarantees that no append took effect
// across every attempt of the operation, not just the final one.
func HasNoSideEffects(err error) bool {
	var indefinite *AppendIndefiniteFailureError
	if errors.As(err, &indefinite) {
		return false
	}
	if errors.Is(err, ErrSessionClosed) || isConnectError(err) {
		return true
	}
	var classified classifiedError
	return errors.As(err, &classified) && classified.HasNoSideEffects()
}

// withPriorUncertainty wraps a definite final error when an earlier attempt may
// have taken effect. Already indefinite errors are returned unchanged.
// deleteResult treats the deleted resource's own not-found code as success:
// after a retry, the SDK cannot tell whether an earlier attempt deleted it
// (spec M4). Any other error, including another 404 or the code with another
// status, fails as usual.
func deleteResult(err error, notFoundCode string) error {
	var s2Err *S2Error
	if errors.As(err, &s2Err) && s2Err.Code == notFoundCode {
		if _, ok := s2Err.serverCode(); ok {
			return nil
		}
	}
	return err
}

func withPriorUncertainty(err error, priorUncertainty bool) error {
	if err == nil || !priorUncertainty || !HasNoSideEffects(err) {
		return err
	}
	return &AppendIndefiniteFailureError{FinalAttemptError: err}
}

type SeqNumMismatchError struct {
	*S2Error
	ExpectedSeqNum uint64
}

func (e *SeqNumMismatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.S2Error
}

// Typed errors keep the body as their message and have no code (spec E2).
func newSeqNumMismatchError(status int, body string, expectedSeqNum uint64) *SeqNumMismatchError {
	return &SeqNumMismatchError{
		S2Error: &S2Error{
			Message: body,
			Status:  status,
			Origin:  "server",
		},
		ExpectedSeqNum: expectedSeqNum,
	}
}

type FencingTokenMismatchError struct {
	*S2Error
	ExpectedFencingToken string
}

func newFencingTokenMismatchError(status int, body string, expectedToken string) *FencingTokenMismatchError {
	return &FencingTokenMismatchError{
		S2Error: &S2Error{
			Message: body,
			Status:  status,
			Origin:  "server",
		},
		ExpectedFencingToken: expectedToken,
	}
}

func (e *FencingTokenMismatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.S2Error
}

type RangeNotSatisfiableError struct {
	*S2Error
	// The current tail position of the stream, if available.
	Tail *StreamPosition
}

func newRangeNotSatisfiableError(status int, body string, tail *StreamPosition) *RangeNotSatisfiableError {
	return &RangeNotSatisfiableError{
		S2Error: &S2Error{
			Message: body,
			Status:  status,
			Origin:  "server",
		},
		Tail: tail,
	}
}

func (e *RangeNotSatisfiableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.S2Error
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
			return newRangeNotSatisfiableError(status, string(trimmed), &StreamPosition{
				SeqNum:    *payload.Tail.SeqNum,
				Timestamp: *payload.Tail.Timestamp,
			})
		}
	}

	if len(trimmed) > 0 && utf8.Valid(trimmed) {
		var apiErr ErrorInfo
		if json.Unmarshal(trimmed, &apiErr) == nil && apiErr.Message != "" {
			return &S2Error{
				Message: apiErr.Message,
				Code:    apiErr.Code,
				Status:  status,
				Origin:  "server",
			}
		}
		return &S2Error{
			Message: string(trimmed),
			Status:  status,
			Origin:  "server",
		}
	}

	return &S2Error{
		Message: statusFallbackMessage(status),
		Status:  status,
		Origin:  "server",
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
func newBodyReadError(status int) *S2Error {
	return &S2Error{
		Message: statusFallbackMessage(status),
		Status:  status,
		Origin:  "server",
	}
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
	var classified classifiedError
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
