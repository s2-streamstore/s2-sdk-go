//go:build specvectors

// Runners for the shared conformance vectors in s2-specs/sdk/vectors. They
// run in their own CI job and fail until the SDK conforms (spec Conformance).

package s2

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const vectorsDir = "../s2-specs/sdk/vectors"

const (
	outcomeValid      = "valid"
	outcomeValidation = "ValidationError"
	outcomeClean      = "clean"
	opDisconnect      = "disconnect"
	unsetLabel        = "unset"
)

type vectorCase struct {
	Rule string `json:"rule"`
	Name string `json:"name"`
}

func (c vectorCase) label() string { return c.Rule + " " + c.Name }

// runVectors runs every case in file as its own subtest, so one failing case
// doesn't hide the rest.
func runVectors[T interface{ label() string }](t *testing.T, file string, run func(t *testing.T, c T)) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(vectorsDir, file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	var doc struct {
		Cases []T `json:"cases"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("decode %s: %v", file, err)
	}
	for i, c := range doc.Cases {
		t.Run(fmt.Sprintf("%03d %s", i, c.label()), func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panicked: %v", r)
				}
			}()
			run(t, c)
		})
	}
}

// errorKind names an error by its spec type, mapping the Go errors that stand
// in for one today.
func errorKind(err error) string {
	var (
		indefinite *IndefiniteAppendError
		seqNum     *SeqNumMismatchError
		token      *FencingTokenMismatchError
		unwritten  *ReadUnwrittenError
		aborted    *AbortedError
		lost       *ConnectionLostError
		timeout    *TimeoutError
		s2Err      *ServerError
	)
	switch {
	case isSessionClosed(err):
		return "SessionClosedError"
	case errors.As(err, &aborted):
		return "AbortedError"
	case errors.As(err, &indefinite):
		return "IndefiniteAppendError"
	case errors.As(err, &seqNum):
		return "SeqNumMismatchError"
	case errors.As(err, &token):
		return "FencingTokenMismatchError"
	case errors.As(err, &unwritten):
		return "ReadUnwrittenError"
	case isValidationError(err):
		return "ValidationError"
	case isProtocolError(err):
		return "ProtocolError"
	case isConnectError(err):
		return "ConnectError"
	case errors.As(err, &lost):
		return "ConnectionLostError"
	case errors.As(err, &timeout):
		return "TimeoutError"
	case errors.As(err, &s2Err):
		return "ServerError"
	default:
		return fmt.Sprintf("%T (%v)", err, err)
	}
}

func isValidationError(err error) bool {
	var validationErr *ValidationError
	return errors.As(err, &validationErr)
}

func isProtocolError(err error) bool {
	var protoErr *ProtocolError
	return errors.As(err, &protoErr)
}

// requestRecorder keeps every request for inspection and answers it with
// respond, or with a 400 when respond is nil, so a call that passes validation
// shows up as a sent request.
type requestRecorder struct {
	respond func() *http.Response

	mu   sync.Mutex
	reqs []*http.Request
}

func (r *requestRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"code":"invalid","message":"vector runner"}`)),
	}
	if r.respond != nil {
		resp = r.respond()
	}
	resp.Request = req
	return resp, nil
}

func (r *requestRecorder) take() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	reqs := r.reqs
	r.reqs = nil
	return reqs
}

func (r *requestRecorder) clientOptions() *ClientOptions {
	return &ClientOptions{
		HTTPClient:  &http.Client{Transport: r},
		RetryConfig: &RetryConfig{MaxAttempts: new(1)},
	}
}

func newRecordingClient(t testing.TB) (*Client, *requestRecorder) {
	rec := &requestRecorder{}
	client := newTestClient(t, rec.clientOptions())
	client.streamingClient = &http.Client{Transport: rec}
	return client, rec
}

// sendOutcome classifies a call that sends a request once its input is valid.
func sendOutcome(err error, rec *requestRecorder) string {
	sent := len(rec.take())
	switch {
	case isValidationError(err) && sent == 0:
		return outcomeValidation
	case isValidationError(err):
		return fmt.Sprintf("ValidationError after sending %d request(s)", sent)
	case sent > 0:
		return outcomeValid
	case err != nil:
		return fmt.Sprintf("error without sending: %v", err)
	default:
		return "no request sent"
	}
}

// openOutcome classifies a constructor or open call, which sends nothing.
func openOutcome(err error) string {
	switch {
	case err == nil:
		return outcomeValid
	case isValidationError(err):
		return outcomeValidation
	default:
		return fmt.Sprintf("error: %v", err)
	}
}

func expectOutcome(t *testing.T, call, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %s, want %s", call, got, want)
	}
}

// expectString reads an expected outcome, taking the if_representable branch
// when there is one: callers use it only where a uint64 represents every
// value the case derives.
func expectString(t *testing.T, expect json.RawMessage) string {
	t.Helper()
	var s string
	if json.Unmarshal(expect, &s) == nil {
		return s
	}
	var branches struct {
		IfRepresentable string `json:"if_representable"`
	}
	if err := json.Unmarshal(expect, &branches); err != nil || branches.IfRepresentable == "" {
		t.Fatalf("unexpected expect: %s", expect)
	}
	return branches.IfRepresentable
}

// representable takes the if_representable branch of an expectation when it
// has one: callers use it only where a uint64 represents every value the case
// derives.
func representable(expect json.RawMessage) json.RawMessage {
	var branches struct {
		IfRepresentable json.RawMessage `json:"if_representable"`
	}
	if json.Unmarshal(expect, &branches) == nil && branches.IfRepresentable != nil {
		return branches.IfRepresentable
	}
	return expect
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func hexHeaders(t *testing.T, pairs [][2]string) []Header {
	t.Helper()
	headers := make([]Header, 0, len(pairs))
	for _, p := range pairs {
		headers = append(headers, Header{Name: mustHex(t, p[0]), Value: mustHex(t, p[1])})
	}
	return headers
}

// vectorNumber is a numeric vector value: a decimal string that may also be
// "NaN", "Infinity", "-Infinity", or a decimal fraction.
type vectorNumber string

// integer returns the value as an integer, or false if it is not finite and
// whole.
func (n vectorNumber) integer() (*big.Int, bool) {
	return new(big.Int).SetString(string(n), 10)
}

// uint64Value skips the case when the value can't be expressed as a Go
// uint64, which the vectors allow for type-system limits.
func (n vectorNumber) uint64Value(t *testing.T) uint64 {
	t.Helper()
	v, ok := n.integer()
	if !ok || !v.IsUint64() {
		t.Skipf("%s is not expressible as uint64", n)
	}
	return v.Uint64()
}

// intValue converts for a field the SDK types as a signed integer. A value the
// type can't hold is skipped, unless the spec says it is valid: then the type
// is too narrow and the case fails.
func (n vectorNumber) intValue(t *testing.T, field string, bits int, valid bool) int64 {
	t.Helper()
	v, ok := n.integer()
	limit := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	if ok && v.Cmp(limit) < 0 && v.Cmp(new(big.Int).Neg(limit)) >= 0 {
		return v.Int64()
	}
	if ok && valid {
		t.Fatalf("%s is int%d and can't hold the valid value %s", field, bits, n)
	}
	t.Skipf("%s is not expressible as int%d", n, bits)
	return 0
}

// uintValue converts for a field the SDK types as an unsigned integer. A value
// the type can't hold is skipped, unless the spec says it is valid: then the
// type is too narrow and the case fails.
func (n vectorNumber) uintValue(t *testing.T, field string, bits int, valid bool) uint64 {
	t.Helper()
	v, ok := n.integer()
	if ok && v.Sign() >= 0 && v.BitLen() <= bits {
		return v.Uint64()
	}
	if ok && valid {
		t.Fatalf("%s is uint%d and can't hold the valid value %s", field, bits, n)
	}
	t.Skipf("%s is not expressible as uint%d", n, bits)
	return 0
}

// millis converts a duration in milliseconds.
func (n vectorNumber) millis(t *testing.T) time.Duration {
	t.Helper()
	v, ok := n.integer()
	if !ok || !v.IsInt64() || v.Int64() > math.MaxInt64/int64(time.Millisecond) || v.Int64() < math.MinInt64/int64(time.Millisecond) {
		t.Skipf("%s ms is not expressible as time.Duration", n)
	}
	return time.Duration(v.Int64()) * time.Millisecond
}

// wholeSeconds converts milliseconds for a field the SDK types as integer
// seconds, where a fractional second can't be expressed.
func (n vectorNumber) wholeSeconds(t *testing.T) vectorNumber {
	t.Helper()
	v, ok := n.integer()
	if !ok {
		t.Skipf("%s ms is not expressible as integer seconds", n)
	}
	secs, rem := new(big.Int).QuoRem(v, big.NewInt(1000), new(big.Int))
	if rem.Sign() != 0 {
		t.Skipf("%s ms is not a whole number of seconds", n)
	}
	return vectorNumber(secs.String())
}
