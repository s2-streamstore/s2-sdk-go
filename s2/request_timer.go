package s2

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptrace"
	"sync"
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

// requestTimer times one request and records whether it got a connection.
type requestTimer struct {
	cancel            context.CancelCauseFunc
	requestTimeout    time.Duration
	connectionTimeout time.Duration

	mu sync.Mutex
	// timer is nil when the request is not timed.
	timer *time.Timer
	// cause is why the timer cancels the request. It changes only while the
	// timer is stopped, so once the timer fires, cause is the timeout that
	// expired.
	cause error
	// paused is set while no timeout runs: waiting for a connection with no
	// connection timeout.
	paused bool
	// stopped is set once stop has run; result is what it returned.
	stopped bool
	result  error
	// connecting is set from the request's first GetConn until its first
	// GotConn; connected from its first GotConn on. net/http may resend a
	// request on a new connection, so a request that had a connection may
	// have been sent.
	connecting bool
	connected  bool
	// established is set once the pool has a socket for the request but is
	// still waiting for the server's HTTP/2 settings. The request timeout
	// runs from then on, though nothing has been sent yet.
	established bool
}

type requestTimerKey struct{}

// timeRequest bounds a request sent with the returned context. Until the
// request has a connection, the connection timeout bounds the wait for one,
// which may be queued behind another request's dial. From its first
// connection, the request timeout runs (spec T7a, T7b). A transport that
// reports neither event is timed from the start. When a timeout expires,
// timeRequest calls cancel with errNoConnection or errRequestTimedOut.
//
// The returned function ends the timing. It returns nil if no timeout had
// expired, or else the cause of the one that did. Later calls return the
// same. A request timeout of 0 or less means no timing.
func timeRequest(ctx context.Context, cancel context.CancelCauseFunc, requestTimeout, connectionTimeout time.Duration) (context.Context, func() error) {
	t := &requestTimer{
		cancel:            cancel,
		requestTimeout:    requestTimeout,
		connectionTimeout: connectionTimeout,
		cause:             errRequestTimedOut,
	}
	if requestTimeout > 0 {
		t.timer = time.AfterFunc(requestTimeout, t.fire)
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { t.getConn() },
		GotConn: func(httptrace.GotConnInfo) { t.gotConn() },
	})
	return context.WithValue(ctx, requestTimerKey{}, t), t.stop
}

func (t *requestTimer) fire() {
	t.mu.Lock()
	cause := t.cause
	t.mu.Unlock()
	t.cancel(cause)
}

func (t *requestTimer) getConn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connected {
		return
	}
	t.connecting = true
	t.restartLocked(errNoConnection, t.connectionTimeout)
}

func (t *requestTimer) gotConn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connected {
		return
	}
	t.connecting = false
	t.connected = true
	if !t.established {
		t.restartLocked(errRequestTimedOut, t.requestTimeout)
	}
}

// connectionEstablished starts the request timeout once the pool has
// connected the request's socket (TCP, and TLS on https) but is still waiting
// for the server's HTTP/2 settings. The connection timeout bounds only
// establishing the connection (spec T7a). The request still counts as
// connecting, since nothing has been sent.
func (t *requestTimer) connectionEstablished() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connected || t.established {
		return
	}
	t.established = true
	t.restartLocked(errRequestTimedOut, t.requestTimeout)
}

// resetConnecting returns the timer to the connecting state when the pool
// transparently retries a request that failed before writing any header or
// body bytes on a stale connection (spec C13, T7a, T7b).
func (t *requestTimer) resetConnecting() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	if t.timer != nil && !t.paused && !t.timer.Stop() {
		// The timer already fired; keep the state it observed.
		return
	}
	t.connecting = true
	t.connected = false
	t.established = false
	if t.timer != nil {
		t.cause = errNoConnection
		t.paused = t.connectionTimeout <= 0
		if !t.paused {
			t.timer.Reset(t.connectionTimeout)
		}
	}
}

// restartLocked runs the timer for d, canceling with cause, unless it was
// stopped or has fired. A d of 0 or less pauses it.
func (t *requestTimer) restartLocked(cause error, d time.Duration) {
	if t.timer == nil || t.stopped {
		return
	}
	if !t.timer.Stop() && !t.paused {
		return
	}
	t.cause = cause
	t.paused = d <= 0
	if !t.paused {
		t.timer.Reset(d)
	}
}

func (t *requestTimer) stop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return t.result
	}
	t.stopped = true
	if t.timer != nil && !t.timer.Stop() && !t.paused {
		// The timer fired. Its callback may not have canceled the request
		// yet, but cause no longer changes.
		t.result = t.cause
	}
	return t.result
}

func timerFrom(ctx context.Context) *requestTimer {
	t, _ := ctx.Value(requestTimerKey{}).(*requestTimer)
	return t
}

// failedConnecting reports whether a request sent with ctx failed while it
// was waiting for its first connection, so it sent nothing. A transport that
// reports no connection events never counts as connecting.
func failedConnecting(ctx context.Context) bool {
	t := timerFrom(ctx)
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connecting && !t.connected
}

// hadConnection reports whether a request sent with ctx ever got a
// connection, so it may have been sent.
func hadConnection(ctx context.Context) bool {
	t := timerFrom(ctx)
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}

// requestTimeoutError returns the error for a request sent with ctx that
// timeRequest canceled, or nil if it did not. It also returns nil when err is
// already an [S2Error], such as a response status, even if the timer cut off
// its body (spec T7). A ctx the caller canceled first keeps the caller's
// cause, so its result is nil.
func requestTimeoutError(ctx context.Context, err error, what string, requestTimeout, connectionTimeout time.Duration) S2Error {
	var classified S2Error
	if errors.As(err, &classified) {
		return nil
	}
	return timeoutError(ctx, context.Cause(ctx), what, requestTimeout, connectionTimeout)
}

// timeoutError returns the error for a request sent with ctx whose timer
// fired with cause, or nil if cause is not a timer's. If the connection
// timeout fired just as the request got a connection, the request may have
// been sent, so the error is a TimeoutError, not a ConnectError (spec E3).
func timeoutError(ctx context.Context, cause error, what string, requestTimeout, connectionTimeout time.Duration) S2Error {
	switch {
	case errors.Is(cause, errRequestTimedOut):
		return &TimeoutError{Message: fmt.Sprintf("%s timed out after %v", what, requestTimeout)}
	case errors.Is(cause, errNoConnection) && hadConnection(ctx):
		return &TimeoutError{Message: fmt.Sprintf("%s got a connection just as the %v connection timeout expired", what, connectionTimeout)}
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
		_ = stop()
		cancel(nil)
	}
}
