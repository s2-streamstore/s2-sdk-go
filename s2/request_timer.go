package s2

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

var (
	// errRequestTimedOut is the cancel cause of a request whose response took
	// longer than the request timeout.
	errRequestTimedOut = errors.New("request timed out")
	// errNoConnection is the cancel cause of a request that got no connection
	// within the connection timeout.
	errNoConnection = errors.New("request got no connection")
)

// timeRequest bounds a request sent with the returned context. Until the
// request has a connection, the connection timeout bounds the wait for one,
// which may be queued behind another request's dial. Then the request timeout
// starts (spec T7a, T7b). A transport that reports neither event is timed from
// the start. When a timeout expires, timeRequest calls cancel with
// errNoConnection or errRequestTimedOut.
//
// The returned function ends the timing and reports whether it did so
// before a timeout expired. A request timeout of 0 or less means no timing.
func timeRequest(ctx context.Context, cancel context.CancelCauseFunc, requestTimeout, connectionTimeout time.Duration) (context.Context, func() bool) {
	if requestTimeout <= 0 {
		return ctx, func() bool { return true }
	}
	var connecting atomic.Bool
	timer := time.AfterFunc(requestTimeout, func() {
		if connecting.Load() {
			cancel(errNoConnection)
		} else {
			cancel(errRequestTimedOut)
		}
	})
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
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
	})
	return ctx, timer.Stop
}

// requestTimeoutError returns the error for a request that timeRequest
// canceled, or nil if it did not. It also returns nil when err is already an
// [S2Error], such as a response status, even if the timer cut off its body
// (spec T7). A ctx the caller canceled first keeps the caller's cause, so its
// result is nil.
func requestTimeoutError(ctx context.Context, err error, what string, requestTimeout, connectionTimeout time.Duration) S2Error {
	var classified S2Error
	if errors.As(err, &classified) {
		return nil
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errRequestTimedOut):
		return &TimeoutError{Message: fmt.Sprintf("%s timed out after %v", what, requestTimeout)}
	case errors.Is(cause, errNoConnection):
		return &ConnectError{Message: fmt.Sprintf("failed to connect during %s: no connection within %v", what, connectionTimeout)}
	}
	return nil
}

// withRequestTimeout returns a context for one request, timed as timeRequest
// describes, and a function to call once the response has been read.
func withRequestTimeout(ctx context.Context, requestTimeout, connectionTimeout time.Duration) (context.Context, func()) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	reqCtx, stop := timeRequest(reqCtx, cancel, requestTimeout, connectionTimeout)
	return reqCtx, func() {
		stop()
		cancel(nil)
	}
}
