package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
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

// spec: r1 E8, L2
func TestSDKLogsAtDebugOnly(t *testing.T) {
	handler := &recordingHandler{}
	logger := slog.New(handler)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unavailable := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
	})
	retryCfg := &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)}

	// A unary call that retries, then fails.
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: unavailable},
		RetryConfig: retryCfg,
		Logger:      logger,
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
	future, err := appendSession.submitAsync(&AppendInput{Records: []AppendRecord{{Body: []byte("a")}}})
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
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "error" {
				loggedErrors++
			}
			return true
		})
		if r.Level > slog.LevelDebug {
			t.Errorf("logged at %s: %s", r.Level, r.Message)
		}
	}
	if loggedErrors == 0 {
		t.Fatal("expected the failures to be logged at debug level")
	}
}

// Without a Logger, the SDK logs nothing, not even through slog's default
// logger.
//
// spec: r1 L1
func TestSDKLogsNothingWithoutLogger(t *testing.T) {
	handler := &recordingHandler{}
	// slog.SetDefault also sends the log package's output to the handler.
	prevLogger, prevOutput, prevFlags := slog.Default(), log.Writer(), log.Flags()
	defer func() {
		slog.SetDefault(prevLogger)
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	}()
	slog.SetDefault(slog.New(handler))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unavailable := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: unavailable},
		RetryConfig: &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
	})
	client.streamingClient = &http.Client{Transport: unavailable}
	stream := client.Basin("my-basin").Stream("s")
	if _, err := stream.CheckTail(ctx); err == nil {
		t.Fatal("expected check tail to fail")
	}
	session, err := stream.ReadSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for session.Next() {
	}
	_ = session.Close()

	handler.mu.Lock()
	defer handler.mu.Unlock()
	for _, r := range handler.records {
		t.Errorf("logged without a Logger: %s", r.Message)
	}
}

// spec: r1 L3
func TestSecretsStayOutOfLogsAndErrors(t *testing.T) {
	const (
		token   = "secret-access-token"
		keyText = "c2VjcmV0LWtleS1tYXRlcmlhbC0zMi1ieXRlcy1sb25n"
		body    = "secret-record-body"
	)
	key, err := NewEncryptionKey(keyText)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	var logsMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(lockedWriter{w: &logs, mu: &logsMu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unavailable := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try later"}`), nil
	})
	client, err := New(token, &ClientOptions{
		Endpoints:   testEndpoints,
		HTTPClient:  &http.Client{Transport: unavailable},
		RetryConfig: &RetryConfig{MaxAttempts: 2, MinBaseDelay: Ptr(time.Millisecond), MaxBaseDelay: Ptr(time.Millisecond)},
		Logger:      logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.streamingClient = &http.Client{Transport: unavailable}
	opts := &StreamOptions{EncryptionKey: &key}
	stream := client.Basin("my-basin").StreamWithOptions("s", opts)
	input := &AppendInput{Records: []AppendRecord{{Body: []byte(body), Headers: []Header{NewHeader("h", body)}}}}

	var out strings.Builder
	_, err = stream.Append(ctx, input)
	fmt.Fprintln(&out, err)
	_, err = stream.Read(ctx, nil)
	fmt.Fprintln(&out, err)
	readSession, err := stream.ReadSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for readSession.Next() {
	}
	fmt.Fprintln(&out, readSession.Err())
	_ = readSession.Close()
	appendSession, err := stream.AppendSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := appendSession.Submit(ctx, input)
	fmt.Fprintln(&out, err)
	if ticket != nil {
		_, err = ticket.Ack(ctx)
		fmt.Fprintln(&out, err)
	}
	fmt.Fprintln(&out, appendSession.Close())
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		fmt.Fprintf(&out, verb+"\n", *stream)
		fmt.Fprintf(&out, verb+"\n", *opts)
		fmt.Fprintf(&out, verb+"\n", key)
	}

	logsMu.Lock()
	defer logsMu.Unlock()
	if logs.Len() == 0 {
		t.Fatal("expected the failing calls to log")
	}
	for name, text := range map[string]string{"logs": logs.String(), "errors and formatting": out.String()} {
		for _, secret := range []string{token, keyText, "secret-key-material-32-bytes-long", body} {
			if strings.Contains(text, secret) {
				t.Errorf("%s contain %q:\n%s", name, secret, text)
			}
		}
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
