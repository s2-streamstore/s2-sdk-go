package s2

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type fakeNetErr struct{}

func (fakeNetErr) Error() string   { return "net failure" }
func (fakeNetErr) Timeout() bool   { return false }
func (fakeNetErr) Temporary() bool { return true }

func TestWithRetries_RetryableStatusRetries(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	attempts := 0
	result, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		attempts++
		if attempts < 3 {
			return 0, &ServerError{Status: 503}
		}
		return 42, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != 42 {
		t.Fatalf("expected result 42, got %d", result)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
}

func TestWithRetries_NonRetryableStatusStops(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	// A typed error must come back as is, so callers keep its type and
	// payload (spec T1: the final error is the last attempt's own error).
	want := newReadUnwrittenError(416, "", StreamPosition{SeqNum: 5})
	attempts := 0
	_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		attempts++
		return 0, want
	})
	if err != want {
		t.Fatalf("expected the attempt's own error %v, got %T %v", want, err, err)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestWithRetries_MaxAttemptsRespected(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	attempts := 0
	_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		attempts++
		return 0, &ServerError{Status: 503}
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestWithRetries_NetworkErrorRetries(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	attempts := 0
	_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		attempts++
		if attempts < 2 {
			return 0, makeConnectionLostError(fakeNetErr{}, "test")
		}
		return 7, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestWithAppendRetries_PreservesUncertaintyAcrossAttempts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		responses    []error
		wantWrapped  bool
		wantDefinite bool
		wantAttempts int
	}{
		{
			"indefinite then definite",
			[]error{serverError(503, "unavailable"), serverError(403, "permission_denied")},
			true, false, 2,
		},
		{
			"both indefinite",
			[]error{serverError(503, "unavailable"), serverError(500, "other"), serverError(503, "unavailable")},
			false, false, 3,
		},
		{
			"both definite",
			[]error{serverError(429, "rate_limited"), serverError(403, "permission_denied")},
			false, true, 2,
		},
		{
			"indefinite then retryable definite exhausts",
			[]error{serverError(503, "unavailable"), serverError(429, "rate_limited"), serverError(429, "rate_limited")},
			true, false, 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyAll}
			attempts := 0
			_, err := withAppendRetries(context.Background(), opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
				resp := tc.responses[attempts]
				attempts++
				return nil, resp
			})
			if attempts != tc.wantAttempts {
				t.Fatalf("expected %d attempts, got %d", tc.wantAttempts, attempts)
			}
			final := tc.responses[tc.wantAttempts-1]
			var indefinite *IndefiniteAppendError
			if got := errors.As(err, &indefinite); got != tc.wantWrapped {
				t.Fatalf("wrapped = %v, want %v (err: %v)", got, tc.wantWrapped, err)
			}
			if got := hasNoSideEffects(err); got != tc.wantDefinite {
				t.Fatalf("HasNoSideEffects = %v, want %v: %v", got, tc.wantDefinite, err)
			}
			if tc.wantWrapped && indefinite.FinalAttemptError() != final {
				t.Fatalf("FinalAttemptError = %v, want %v", indefinite.FinalAttemptError(), final)
			}
			if !tc.wantWrapped && err != final {
				t.Fatalf("expected the final attempt error, got %v", err)
			}
		})
	}
}

func TestWithAppendRetries_SuccessAfterIndefiniteFailure(t *testing.T) {
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyAll}
	attempts := 0
	ack, err := withAppendRetries(context.Background(), opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		if attempts == 1 {
			return nil, serverError(503, "unavailable")
		}
		return &AppendAck{}, nil
	})
	if err != nil || ack == nil || attempts != 2 {
		t.Fatalf("expected success on second attempt, got ack=%v err=%v attempts=%d", ack, err, attempts)
	}
}

func serverError(status int, code string) *ServerError {
	return &ServerError{Message: code, Code: code, Status: status}
}

func TestWithAppendRetries_NoSideEffectsWithoutMatchSeqNum(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		return nil, &ServerError{Status: 503}
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestWithAppendRetries_NoSideEffectsDoesNotRetryCodelessServerError(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		return nil, &ServerError{Status: 503}
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestWithAppendRetries_NoSideEffectsRetriesNoSideEffectServerError(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		if attempts < 2 {
			return nil, &ServerError{Status: 429, Code: "rate_limited"}
		}
		return &AppendAck{}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestWithAppendRetries_NoSideEffectsRetriesTransactionConflict(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		if attempts < 2 {
			return nil, &ServerError{Status: 409, Code: "transaction_conflict"}
		}
		return &AppendAck{}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestWithAppendRetries_NoSideEffectsDoesNotRetryUnavailable(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		return nil, &ServerError{Status: 503, Code: "unavailable"}
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestWithAppendRetries_NoSideEffectsNetworkError(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		return nil, makeConnectionLostError(fakeNetErr{}, "test")
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func dialRefusedError() error {
	return &url.Error{Op: "Post", URL: "http://example.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
}

func TestWithAppendRetries_NoSideEffectsRetriesDialError(t *testing.T) {
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond), AppendRetryPolicy: AppendRetryPolicyNoSideEffects}

	attempts := 0
	_, err := withAppendRetries(context.Background(), opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		if attempts == 1 {
			return nil, transportError(dialRefusedError(), "test")
		}
		return nil, serverError(429, "rate_limited")
	})
	if attempts != 2 {
		t.Fatalf("expected the refused dial to be retried, got %d attempts", attempts)
	}
	// The refused dial sent nothing, so the final error stays definite.
	if !hasNoSideEffects(err) {
		t.Fatalf("expected a definite final error, got %v", err)
	}

	_, err = withAppendRetries(context.Background(), opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		return nil, transportError(dialRefusedError(), "test")
	})
	if !hasNoSideEffects(err) {
		t.Fatalf("expected a definite error when every dial was refused, got %v", err)
	}
}

func TestWithRetries_ContextCancellationStopsRetryLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(50*time.Millisecond, cancel)

	cfg := &RetryConfig{MaxAttempts: 5, MinBaseDelay: Ptr(200 * time.Millisecond), MaxBaseDelay: Ptr(200 * time.Millisecond)}

	attempts := 0
	start := time.Now()
	_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		attempts++
		return 0, &ServerError{Status: 503, Message: "Service Unavailable"}
	})
	duration := time.Since(start)

	if !isAborted(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
	if duration > 350*time.Millisecond {
		t.Fatalf("expected retry loop to stop quickly after cancellation, took %v", duration)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt before cancellation, got %d", attempts)
	}
}

func TestWithAppendRetries_ContextCancellationStopsRetryLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(50*time.Millisecond, cancel)

	cfg := &RetryConfig{
		MaxAttempts:       5,
		MinBaseDelay:      Ptr(200 * time.Millisecond),
		MaxBaseDelay:      Ptr(200 * time.Millisecond),
		AppendRetryPolicy: AppendRetryPolicyAll,
	}

	attempts := 0
	start := time.Now()
	_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) {
		attempts++
		return nil, &ServerError{Status: 503, Message: "Service Unavailable"}
	})
	duration := time.Since(start)

	if !isAborted(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
	if duration > 350*time.Millisecond {
		t.Fatalf("expected append retry loop to stop quickly after cancellation, took %v", duration)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 append attempt before cancellation, got %d", attempts)
	}
}

func TestWithRetries_NonS2ErrorPropagates(t *testing.T) {
	ctx := context.Background()
	cfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	sentinel := errors.New("boom")
	_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) {
		return 0, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
}

func TestNonIdempotentCallsRetryOnlyDefiniteErrors(t *testing.T) {
	calls := []struct {
		name string
		call func(*Client) error
	}{
		{"issue access token", func(c *Client) error {
			_, err := c.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{ID: "token-1"})
			return err
		}},
		{"create network policy", func(c *Client) error {
			_, err := c.NetworkPolicies.Create(context.Background(), CreateNetworkPolicyArgs{Slug: "policy"})
			return err
		}},
	}
	failures := []struct {
		name         string
		fail         func() (*http.Response, error)
		wantAttempts int
	}{
		{"definite rate limit is retried", func() (*http.Response, error) {
			return jsonResponse(http.StatusTooManyRequests, "", `{"code":"rate_limited","message":"slow down"}`), nil
		}, 2},
		{"indefinite unavailable is not retried", func() (*http.Response, error) {
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"unavailable"}`), nil
		}, 1},
		{"connection reset after sending is not retried", func() (*http.Response, error) {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		}, 1},
		{"server error quoting a handshake timeout is not retried", func() (*http.Response, error) {
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"upstream: net/http: TLS handshake timeout"}`), nil
		}, 1},
		{"refused connection is retried", func() (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}, 2},
	}
	for _, call := range calls {
		for _, failure := range failures {
			t.Run(call.name+"/"+failure.name, func(t *testing.T) {
				attempts := 0
				client := newTestClient(t, &ClientOptions{
					HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						attempts++
						if attempts == 1 {
							return failure.fail()
						}
						return jsonResponse(http.StatusCreated, "", `{}`), nil
					})},
					RetryConfig: &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
				})
				err := call.call(client)
				if attempts != failure.wantAttempts {
					t.Fatalf("expected %d attempts, got %d (err %v)", failure.wantAttempts, attempts, err)
				}
				if (failure.wantAttempts == 2) != (err == nil) {
					t.Fatalf("unexpected result after %d attempts: %v", attempts, err)
				}
			})
		}
	}
}

func TestIssueRetriesTLSHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			defer conn.Close() // hold the connection without ever answering the handshake
		}
	}()

	endpoint := "https://" + ln.Addr().String()
	client := newTestClient(t, &ClientOptions{
		Endpoints:         &Endpoints{Account: endpoint, Basin: endpoint},
		ConnectionTimeout: 100 * time.Millisecond,
		RetryConfig:       &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	})
	_, err = client.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{ID: "token-1"})
	if err == nil {
		t.Fatal("expected the handshake to time out")
	}
	if got := accepted.Load(); got != 2 {
		t.Fatalf("expected the handshake timeout to be retried (2 connections), got %d: %v", got, err)
	}
}

// A 429's retry-after-ms raises the retry delay past MaxBaseDelay, on unary
// calls and both kinds of session.
//
// spec: r1 T3
func TestRetriesWaitForRetryAfterMs(t *testing.T) {
	const retryAfter = 200 * time.Millisecond
	retryCfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	rateLimited := func() *http.Response {
		resp := jsonResponse(http.StatusTooManyRequests, "", `{"code":"rate_limited","message":"slow down"}`)
		resp.Header.Set("retry-after-ms", "200")
		return resp
	}
	rateLimitedErr := func() error {
		return withRetryAfter(&ServerError{Status: http.StatusTooManyRequests, Code: "rate_limited"}, http.Header{"Retry-After-Ms": {"200"}})
	}
	stop := func() *http.Response {
		return jsonResponse(http.StatusBadRequest, "", `{"code":"invalid","message":"stop"}`)
	}

	cases := map[string]func(t *testing.T, attempt func()){
		"unary": func(t *testing.T, attempt func()) {
			first := true
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				attempt()
				if first {
					first = false
					return rateLimited(), nil
				}
				return jsonResponse(http.StatusOK, "", `[]`), nil
			})
			client := newTestClient(t, &ClientOptions{
				Endpoints:   testEndpoints,
				HTTPClient:  &http.Client{Transport: rt, Timeout: time.Second},
				RetryConfig: retryCfg,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := client.Locations.List(ctx); err != nil {
				t.Fatalf("list locations: %v", err)
			}
		},
		"read session": func(t *testing.T, attempt func()) {
			first := true
			stream := newFrameServedStreamClient(withUserAgent(roundTripFunc(func(*http.Request) (*http.Response, error) {
				attempt()
				if first {
					first = false
					return rateLimited(), nil
				}
				return stop(), nil
			})))
			stream.basinClient.retryConfig = retryCfg
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			session, err := stream.ReadSession(ctx, &ReadOptions{})
			if err != nil {
				t.Fatalf("open read session: %v", err)
			}
			for session.Next() {
			}
			_ = session.Close()
		},
		"append session attempt": func(t *testing.T, attempt func()) {
			stream := newTestStreamClientForAppend(retryCfg)
			first := true
			stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
				attempt()
				transport := newTransportSession(stream, &signalWriteCloser{})
				if first {
					first = false
					transport.reportError(rateLimitedErr())
				} else {
					transport.reportError(&ServerError{Status: http.StatusBadRequest, Code: "invalid"})
				}
				return transport, nil
			}
			appendOneAndClose(t, stream, retryCfg)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var starts []time.Time
			run(t, func() {
				mu.Lock()
				starts = append(starts, time.Now())
				mu.Unlock()
			})
			mu.Lock()
			defer mu.Unlock()
			if len(starts) != 2 {
				t.Fatalf("expected 2 attempts, got %d", len(starts))
			}
			if waited := starts[1].Sub(starts[0]); waited < retryAfter {
				t.Fatalf("retried after %v, want at least %v", waited, retryAfter)
			}
		})
	}
}

// spec: r1 T3
func TestRetryAfterHeaderGrammar(t *testing.T) {
	cases := []struct {
		values []string
		want   time.Duration // 0 when the header is ignored
	}{
		{[]string{" \t250\t "}, 250 * time.Millisecond},
		{[]string{"60001"}, 60 * time.Second},
		{[]string{"18446744073709551616"}, 60 * time.Second},
		{[]string{"100", "100"}, 0},
		{[]string{"250\n"}, 0},
		{[]string{"+100"}, 0},
	}
	for _, tc := range cases {
		resp := jsonResponse(http.StatusTooManyRequests, "", `{"code":"rate_limited","message":"slow down"}`)
		resp.Header[http.CanonicalHeaderKey(retryAfterMsHeader)] = tc.values
		var serverErr *ServerError
		if !errors.As(parseHTTPError(resp), &serverErr) {
			t.Fatalf("%q: expected a ServerError", tc.values)
		}
		if serverErr.retryAfter != tc.want {
			t.Errorf("%q: delay %v, want %v", tc.values, serverErr.retryAfter, tc.want)
		}
	}
}

func appendOneAndClose(t *testing.T, stream *StreamClient, retryCfg *RetryConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := stream.AppendSession(ctx, &AppendSessionOptions{RetryConfig: retryCfg})
	if err != nil {
		t.Fatalf("open append session: %v", err)
	}
	future, err := session.Submit(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if ticket, err := future.Wait(ctx); err == nil {
		_, _ = ticket.Ack(ctx)
	}
	_ = session.Close()
}

func TestPartialRetryConfigKeepsDefaultMaxAttempts(t *testing.T) {
	var attempts int
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts < defaultMaxAttempts {
			return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"retry"}`), nil
		}
		return jsonResponse(http.StatusOK, "", `[]`), nil
	})

	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: rt, Timeout: time.Second},
		RetryConfig: &RetryConfig{MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	})

	if _, err := client.Locations.List(context.Background()); err != nil {
		t.Fatalf("expected success on attempt %d, got %v after %d attempts", defaultMaxAttempts, err, attempts)
	}
}

// spec: r1 T8
func TestRetryLoopsReturnAbortedWhenCanceledDuringAttempt(t *testing.T) {
	cfg := &RetryConfig{MaxAttempts: 3, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}
	loops := map[string]func(context.Context, func(context.Context) error) error{
		"unary": func(ctx context.Context, attempt func(context.Context) error) error {
			_, err := withRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (int, error) { return 0, attempt(ctx) })
			return err
		},
		"append": func(ctx context.Context, attempt func(context.Context) error) error {
			_, err := withAppendRetries(ctx, opScope{}, cfg, nil, func(ctx context.Context) (*AppendAck, error) { return nil, attempt(ctx) })
			return err
		},
	}
	for name, loop := range loops {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts := 0
			err := loop(ctx, func(context.Context) error {
				attempts++
				cancel()
				return &ServerError{Status: 503, Message: "unavailable"}
			})
			if !isAborted(err, context.Canceled) {
				t.Fatalf("expected AbortedError wrapping context.Canceled, got %v", err)
			}
			if attempts != 1 {
				t.Fatalf("expected 1 attempt, got %d", attempts)
			}
		})
	}
}
