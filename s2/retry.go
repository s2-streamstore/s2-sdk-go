package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"time"
)

// Retry configuration.
type RetryConfig struct {
	// Total number of attempts, including the initial try. A value of 1 means
	// no retries. Must not be negative; 0 leaves it unset (3 on a client).
	MaxAttempts int
	// Minimum base delay for exponential backoff. Defaults to 100ms.
	MinBaseDelay *time.Duration
	// Maximum base delay for exponential backoff. Defaults to 1s, and must
	// not be less than MinBaseDelay.
	// Note: actual delay with jitter can be up to 2x this value.
	// A unary call waits longer when the server sends a larger
	// retry-after-ms, up to 60s.
	MaxBaseDelay *time.Duration
	// Policy for retrying append operations. Defaults to AppendRetryPolicyAll.
	AppendRetryPolicy AppendRetryPolicy
}

const (
	defaultMaxAttempts  = 3
	defaultMinBaseDelay = 100 * time.Millisecond
	defaultMaxBaseDelay = 1 * time.Second
)

// Default retry configuration: 3 attempts, with exponential backoff between
// 100ms and 1s. Treat it as read-only; changing it changes the default for
// every client created afterwards.
var DefaultRetryConfig = &RetryConfig{
	MaxAttempts:       defaultMaxAttempts,
	MinBaseDelay:      Ptr(defaultMinBaseDelay),
	MaxBaseDelay:      Ptr(defaultMaxBaseDelay),
	AppendRetryPolicy: AppendRetryPolicyAll,
}

// resolveRetryConfig returns a copy of base with each field that override
// sets replaced, and unset fields at their defaults. It fails with a
// ValidationError if the result is out of range (spec C2).
func resolveRetryConfig(base, override *RetryConfig) (*RetryConfig, error) {
	var out RetryConfig
	if base != nil {
		out = *base
	}
	if o := override; o != nil {
		if o.MaxAttempts != 0 {
			out.MaxAttempts = o.MaxAttempts
		}
		if o.MinBaseDelay != nil {
			out.MinBaseDelay = o.MinBaseDelay
		}
		if o.MaxBaseDelay != nil {
			out.MaxBaseDelay = o.MaxBaseDelay
		}
		if o.AppendRetryPolicy != "" {
			out.AppendRetryPolicy = o.AppendRetryPolicy
		}
	}
	if out.MaxAttempts == 0 {
		out.MaxAttempts = defaultMaxAttempts
	}
	if out.MinBaseDelay == nil {
		out.MinBaseDelay = Ptr(defaultMinBaseDelay)
	}
	if out.MaxBaseDelay == nil {
		out.MaxBaseDelay = Ptr(defaultMaxBaseDelay)
	}
	if out.AppendRetryPolicy == "" {
		out.AppendRetryPolicy = AppendRetryPolicyAll
	}
	// Copy the delays so later changes to the caller's values have no
	// effect (spec C10).
	out.MinBaseDelay = Ptr(*out.MinBaseDelay)
	out.MaxBaseDelay = Ptr(*out.MaxBaseDelay)

	switch {
	case out.MaxAttempts < 0:
		return nil, newValidationError(fmt.Sprintf("MaxAttempts must not be negative, got %d", out.MaxAttempts))
	case *out.MinBaseDelay < 0:
		return nil, newValidationError(fmt.Sprintf("MinBaseDelay must not be negative, got %v", *out.MinBaseDelay))
	case *out.MaxBaseDelay < 0:
		return nil, newValidationError(fmt.Sprintf("MaxBaseDelay must not be negative, got %v", *out.MaxBaseDelay))
	case *out.MinBaseDelay > *out.MaxBaseDelay:
		return nil, newValidationError(fmt.Sprintf("MinBaseDelay (%v) must not exceed MaxBaseDelay (%v)", *out.MinBaseDelay, *out.MaxBaseDelay))
	}
	switch out.AppendRetryPolicy {
	case AppendRetryPolicyAll, AppendRetryPolicyNoSideEffects, appendRetryPolicyNoSideEffectsSpec:
	default:
		return nil, newValidationError(fmt.Sprintf("unknown AppendRetryPolicy %q", out.AppendRetryPolicy))
	}
	return &out, nil
}

func (c *RetryConfig) delays() (time.Duration, time.Duration) {
	minBase, maxBase := defaultMinBaseDelay, defaultMaxBaseDelay
	if c.MinBaseDelay != nil {
		minBase = *c.MinBaseDelay
	}
	if c.MaxBaseDelay != nil {
		maxBase = *c.MaxBaseDelay
	}
	return minBase, maxBase
}

func withRetries[T any](ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (T, error)) (T, error) {
	return labeled(ctx, op, operation, func(ctx context.Context, operation func(context.Context) (T, error)) (T, error) {
		return retryOperation(ctx, config, logger, nil, false, operation)
	})
}

// withReadRetries is withRetries for a read, which ignores the retry budget
// when unbounded (spec T5b).
func withReadRetries[T any](ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, unbounded bool, operation func(context.Context) (T, error)) (T, error) {
	return labeled(ctx, op, operation, func(ctx context.Context, operation func(context.Context) (T, error)) (T, error) {
		return retryOperation(ctx, config, logger, nil, unbounded, operation)
	})
}

// withDefiniteRetries is for non-idempotent calls without a request token,
// such as issuing an access token: an attempt that may have taken effect is
// never repeated, or a lost success would come back as a conflict (spec T2d).
func withDefiniteRetries[T any](ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (T, error)) (T, error) {
	return labeled(ctx, op, operation, func(ctx context.Context, operation func(context.Context) (T, error)) (T, error) {
		return retryOperation(ctx, config, logger, hasNoSideEffects, false, operation)
	})
}

// labeled runs operation through retry, counting its attempts, and labels
// the final error with op (spec E7). The call fails with ClientClosedError
// once its client is closed, and with AbortedError if the client closes while
// it runs (spec C12).
func labeled[T any](ctx context.Context, op opScope, operation func(context.Context) (T, error), retry func(context.Context, func(context.Context) (T, error)) (T, error)) (T, error) {
	bound, release, err := op.life.bind(ctx)
	if err != nil {
		var zero T
		return zero, op.fail(err, 0)
	}
	defer release()
	attempts := 0
	result, err := retry(bound, func(ctx context.Context) (T, error) {
		attempts++
		return operation(ctx)
	})
	if _, aborted := err.(*AbortedError); aborted && closedBy(bound) {
		err = newAbortedError(nil)
	}
	return result, op.fail(err, attempts)
}

// retryOperation retries operation per config; a non-nil safeToRepeat must
// also approve each error before it is retried. When unbounded, it ignores
// config.MaxAttempts.
func retryOperation[T any](ctx context.Context, config *RetryConfig, logger *slog.Logger, safeToRepeat func(error) bool, unbounded bool, operation func(context.Context) (T, error)) (T, error) {
	var zero T

	if config == nil {
		config = DefaultRetryConfig
	}

	maxAttempts := config.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastError error

	for attemptNo := 1; unbounded || attemptNo <= maxAttempts; attemptNo++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, newAbortedError(ctxErr)
		}

		result, err := operation(withAttempt(ctx, attemptNo))
		if err == nil {
			return result, nil
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, newAbortedError(ctxErr)
		}

		lastError = err

		if safeToRepeat != nil && !safeToRepeat(err) {
			return zero, err
		}

		var classified S2Error
		if !errors.As(err, &classified) {
			return zero, err
		}

		if !unbounded && attemptNo == maxAttempts {
			break
		}

		if !classified.IsRetryable() {
			return zero, err
		}

		delay := retryDelay(config, attemptNo, err)
		var attemptLimit any = maxAttempts
		if unbounded {
			attemptLimit = string(ReadRetryPolicyUnbounded)
		}
		logArgs := []any{
			"attempt", attemptNo,
			"max_attempts", attemptLimit,
			"delay", delay,
			"error", err,
		}
		var s2Err *ServerError
		if errors.As(err, &s2Err) {
			logArgs = append(logArgs, "status", s2Err.Status, "code", s2Err.Code)
		}
		logDebug(logger, "s2 retrying after retryable error", logArgs...)
		if err := waitForRetryBackoff(ctx, delay); err != nil {
			return zero, newAbortedError(err)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, newAbortedError(ctxErr)
	}

	return zero, lastError
}

type attemptKey struct{}

// withAttempt records the s2-attempt header value for requests made with ctx:
// one more than the retries consumed from the current budget (spec T4).
func withAttempt(ctx context.Context, attempt int) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt)
}

// attemptFromContext returns the attempt recorded by withAttempt, or 1 for a
// request made outside a retry loop.
func attemptFromContext(ctx context.Context) int {
	if attempt, ok := ctx.Value(attemptKey{}).(int); ok {
		return attempt
	}
	return 1
}

func waitForRetryBackoff(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryDelay is the backoff before the next attempt, raised to the server's
// retry-after-ms delay when err carries one. parseRetryAfter caps that delay at
// 60 s; MaxBaseDelay doesn't (spec T3).
func retryDelay(config *RetryConfig, attempt int, err error) time.Duration {
	delay := calculateRetryBackoff(config, attempt)
	var s2Err *ServerError
	if errors.As(err, &s2Err) && s2Err.retryAfter > delay {
		return s2Err.retryAfter
	}
	return delay
}

func calculateRetryBackoff(config *RetryConfig, attempt int) time.Duration {
	// guard against non-positive attempt to prevent negative bit shift panic.
	if attempt < 1 {
		return 0
	}

	minBaseDelay, maxBaseDelay := config.delays()
	// Doubling never moves a zero delay, and rand.Int63n panics on zero.
	if minBaseDelay <= 0 || maxBaseDelay <= 0 {
		return 0
	}

	// baseDelay = min((minBaseDelay * 2^(n-1)), maxBaseDelay) without int64 shift overflow.
	baseDelay := minBaseDelay
	for range attempt - 1 {
		if baseDelay >= maxBaseDelay || baseDelay > maxBaseDelay/2 {
			baseDelay = maxBaseDelay
			break
		}
		baseDelay *= 2
	}
	if baseDelay > maxBaseDelay {
		baseDelay = maxBaseDelay
	}

	// jitter = random(0, baseDelay)
	jitter := time.Duration(rand.Int63n(int64(baseDelay)))

	// delay = baseDelay + jitter
	return baseDelay + jitter
}

func withAppendRetries(ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (*AppendAck, error)) (*AppendAck, error) {
	return labeled(ctx, op, operation, func(ctx context.Context, operation func(context.Context) (*AppendAck, error)) (*AppendAck, error) {
		return appendRetryLoop(ctx, config, logger, operation)
	})
}

func appendRetryLoop(ctx context.Context, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (*AppendAck, error)) (*AppendAck, error) {
	if config == nil {
		config = DefaultRetryConfig
	}

	maxAttempts := config.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastError error
	priorUncertainty := false

	for attemptNo := 1; attemptNo <= maxAttempts; attemptNo++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, newAbortedError(ctxErr)
		}

		result, err := operation(withAttempt(ctx, attemptNo))
		if err == nil {
			return result, nil
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, newAbortedError(ctxErr)
		}

		lastError = err

		if !shouldRetryError(err, config) || attemptNo == maxAttempts {
			return nil, withPriorUncertainty(err, priorUncertainty)
		}

		if !hasNoSideEffects(err) {
			priorUncertainty = true
		}
		delay := retryDelay(config, attemptNo, err)
		logDebug(logger, "s2 append retrying after error",
			"attempt", attemptNo,
			"max_attempts", maxAttempts,
			"delay", delay,
			"error", err)
		if err := waitForRetryBackoff(ctx, delay); err != nil {
			return nil, newAbortedError(err)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, newAbortedError(ctxErr)
	}

	return nil, withPriorUncertainty(lastError, priorUncertainty)
}

// isConnectError reports whether err came from establishing a connection,
// so no request bytes were sent and the attempt had no side effects.
func isConnectError(err error) bool {
	var connErr *ConnectError
	if errors.As(err, &connErr) {
		return true
	}
	// A lost connection may have sent the request, whatever its cause.
	var lostErr *ConnectionLostError
	if errors.As(err, &lostErr) {
		return false
	}
	var opErr *net.OpError
	// net/http reports a failed dial to an HTTP proxy as "proxyconnect".
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "proxyconnect") {
		return true
	}
	// net/http verifies the server's certificate during its own handshake,
	// before the request.
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return true
	}
	// net/http reports an expired TLSHandshakeTimeout as an unexported
	// net.Error with this exact message. Match that error itself, so text in
	// a server response can't pass for it. The handshake precedes the request.
	for e := err; e != nil; e = errors.Unwrap(e) {
		if netErr, ok := e.(net.Error); ok && netErr.Timeout() && netErr.Error() == "net/http: TLS handshake timeout" {
			return true
		}
	}
	return false
}
