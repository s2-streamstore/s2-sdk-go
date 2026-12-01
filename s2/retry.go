package s2

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"math/rand"
	"net"
	"time"
)

// Retry configuration.
type RetryConfig struct {
	// Total number of attempts, including the initial try. A value of 1 means no retries. Defaults to 3.
	MaxAttempts int
	// Minimum base delay for exponential backoff. Defaults to 100ms.
	MinBaseDelay time.Duration
	// Maximum base delay for exponential backoff. Defaults to 1s.
	// Note: actual delay with jitter can be up to 2x this value.
	// A unary call waits longer when the server sends a larger retry-after-ms.
	MaxBaseDelay time.Duration
	// Policy for retrying append operations.
	AppendRetryPolicy AppendRetryPolicy
}

const (
	defaultMaxAttempts  = 3
	defaultMinBaseDelay = 100 * time.Millisecond
	defaultMaxBaseDelay = 1 * time.Second
)

// Default retry configuration.
// It retries up to 3 times with exponential backoff between 100ms and 1s.
var DefaultRetryConfig = &RetryConfig{
	MaxAttempts:       defaultMaxAttempts,
	MinBaseDelay:      defaultMinBaseDelay,
	MaxBaseDelay:      defaultMaxBaseDelay,
	AppendRetryPolicy: AppendRetryPolicyAll,
}

// withRetryDefaults returns a copy of cfg with each unset field at its default,
// so a partial config such as {MinBaseDelay: 10ms} still makes 3 attempts
// (spec C2).
func withRetryDefaults(cfg *RetryConfig) *RetryConfig {
	var out RetryConfig
	if cfg != nil {
		out = *cfg
	}
	if out.MaxAttempts <= 0 {
		out.MaxAttempts = defaultMaxAttempts
	}
	if out.MinBaseDelay <= 0 {
		out.MinBaseDelay = defaultMinBaseDelay
	}
	if out.MaxBaseDelay <= 0 {
		out.MaxBaseDelay = defaultMaxBaseDelay
	}
	if out.AppendRetryPolicy == "" {
		out.AppendRetryPolicy = AppendRetryPolicyAll
	}
	return &out
}

func withRetries[T any](ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (T, error)) (T, error) {
	return labeled(op, operation, func(operation func(context.Context) (T, error)) (T, error) {
		return retryOperation(ctx, config, logger, nil, operation)
	})
}

// withDefiniteRetries is for non-idempotent calls without a request token,
// such as issuing an access token: an attempt that may have taken effect is
// never repeated, or a lost success would come back as a conflict (spec T2d).
func withDefiniteRetries[T any](ctx context.Context, op opScope, config *RetryConfig, logger *slog.Logger, operation func(context.Context) (T, error)) (T, error) {
	return labeled(op, operation, func(operation func(context.Context) (T, error)) (T, error) {
		return retryOperation(ctx, config, logger, hasNoSideEffects, operation)
	})
}

// labeled runs operation through retry, counting its attempts, and labels
// the final error with op (spec E7).
func labeled[T any](op opScope, operation func(context.Context) (T, error), retry func(func(context.Context) (T, error)) (T, error)) (T, error) {
	attempts := 0
	result, err := retry(func(ctx context.Context) (T, error) {
		attempts++
		return operation(ctx)
	})
	return result, op.fail(err, attempts)
}

// retryOperation retries operation per config; a non-nil safeToRepeat must
// also approve each error before it is retried.
func retryOperation[T any](ctx context.Context, config *RetryConfig, logger *slog.Logger, safeToRepeat func(error) bool, operation func(context.Context) (T, error)) (T, error) {
	var zero T

	if config == nil {
		config = DefaultRetryConfig
	}

	maxAttempts := config.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastError error

	for attemptNo := 1; attemptNo <= maxAttempts; attemptNo++ {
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

		if attemptNo == maxAttempts {
			break
		}

		if !classified.IsRetryable() {
			return zero, err
		}

		delay := retryDelay(config, attemptNo, err)
		logArgs := []any{
			"attempt", attemptNo,
			"max_attempts", maxAttempts,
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
// retry-after-ms hint when err carries one; the hint is not capped by
// MaxBaseDelay (spec T3).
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

	minBaseDelay := config.MinBaseDelay
	if minBaseDelay <= 0 {
		minBaseDelay = defaultMinBaseDelay
	}
	maxBaseDelay := config.MaxBaseDelay
	if maxBaseDelay <= 0 {
		maxBaseDelay = defaultMaxBaseDelay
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
	return labeled(op, operation, func(operation func(context.Context) (*AppendAck, error)) (*AppendAck, error) {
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
