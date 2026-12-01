package s2

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"
)

type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

// spec: r1 E8
func TestSDKErrorsAreLoggedAtDebugOnly(t *testing.T) {
	handler := &recordingHandler{}
	logger := slog.New(handler)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unavailable := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
	})
	retryCfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: time.Millisecond, MaxBaseDelay: time.Millisecond}

	// A unary call that retries, then fails.
	client := New("token", &ClientOptions{
		BaseURL:          "http://account.test",
		MakeBasinBaseURL: testBasinBaseURL,
		HTTPClient:       &http.Client{Transport: unavailable},
		RetryConfig:      retryCfg,
		Logger:           logger,
	})
	if _, err := client.Basin("my-basin").Stream("s").CheckTail(ctx); err == nil {
		t.Fatal("expected check tail to fail")
	}

	// A read session that retries, then fails.
	reader := newFrameServedStreamClient(unavailable)
	reader.basinClient.logger = logger
	session, err := reader.ReadSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for session.Next() {
	}
	session.Close()

	// An append session whose request fails.
	appender := newTestStreamClientForAppend(&RetryConfig{MaxAttempts: 1})
	appender.logger = logger
	appender.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		return newTransportSession(appender, &signalWriteCloser{err: errors.New("boom")}), nil
	}
	appendSession, err := appender.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	future, err := appendSession.Submit(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
	if err != nil {
		t.Fatal(err)
	}
	if ticket, err := future.Wait(ctx); err == nil {
		_, _ = ticket.Ack(ctx)
	}
	_ = appendSession.Close()

	handler.mu.Lock()
	defer handler.mu.Unlock()
	loggedErrors := 0
	for _, r := range handler.records {
		hasError := false
		r.Attrs(func(a slog.Attr) bool {
			hasError = hasError || a.Key == "error"
			return true
		})
		if !hasError {
			continue
		}
		loggedErrors++
		if r.Level > slog.LevelDebug {
			t.Errorf("error logged at %s: %s", r.Level, r.Message)
		}
	}
	if loggedErrors == 0 {
		t.Fatal("expected the failures to be logged at debug level")
	}
}
