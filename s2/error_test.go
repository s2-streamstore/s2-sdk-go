package s2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDecodeAPIError_WithMessageAndCode(t *testing.T) {
	err := decodeAPIError(400, []byte(`{"code":"bad_request","message":"nope"}`))

	var s2Err *ServerError
	if !errors.As(err, &s2Err) {
		t.Fatalf("expected ServerError, got %T", err)
	}
	if s2Err.Status != 400 {
		t.Fatalf("expected status 400, got %d", s2Err.Status)
	}
	if s2Err.Code != "bad_request" {
		t.Fatalf("expected code bad_request, got %q", s2Err.Code)
	}
	if s2Err.Message != "nope" {
		t.Fatalf("expected message nope, got %q", s2Err.Message)
	}
}

func TestDecodeAPIError_RangeNotSatisfiable_WithTail(t *testing.T) {
	body := []byte(`{"tail":{"seq_num":42,"timestamp":1234}}`)
	err := decodeAPIError(http.StatusRequestedRangeNotSatisfiable, body)

	var rangeErr *ReadUnwrittenError
	if !errors.As(err, &rangeErr) {
		t.Fatalf("expected ReadUnwrittenError, got %T", err)
	}
	if rangeErr.Status != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected status 416, got %d", rangeErr.Status)
	}
	if rangeErr.Tail.SeqNum != 42 {
		t.Fatalf("expected tail seq_num 42, got %d", rangeErr.Tail.SeqNum)
	}
	if rangeErr.Tail.Timestamp != 1234 {
		t.Fatalf("expected tail timestamp 1234, got %d", rangeErr.Tail.Timestamp)
	}
}

func TestWithPriorUncertainty(t *testing.T) {
	definite := &ServerError{Code: "permission_denied", Status: 403}
	indefinite := &ServerError{Code: "unavailable", Status: 503}

	if got := withPriorUncertainty(definite, false); got != definite {
		t.Fatalf("no prior uncertainty should return error unchanged, got %v", got)
	}
	if got := withPriorUncertainty(indefinite, true); got != indefinite {
		t.Fatalf("indefinite error should not be wrapped, got %v", got)
	}

	wrapped := withPriorUncertainty(definite, true)
	var indef *IndefiniteAppendError
	if !errors.As(wrapped, &indef) || indef.FinalAttemptError() != definite {
		t.Fatalf("expected wrapper around final error, got %v", wrapped)
	}
	if hasNoSideEffects(wrapped) || !hasNoSideEffects(definite) || hasNoSideEffects(indefinite) {
		t.Fatal("HasNoSideEffects classification wrong")
	}
	// A caller that finds the definite final error would retry an append
	// that may have taken effect (spec E5b).
	var s2Err *ServerError
	if errors.As(wrapped, &s2Err) {
		t.Fatalf("errors.As found the final attempt error through the wrapper: %v", wrapped)
	}
	if got := withPriorUncertainty(wrapped, true); got != wrapped {
		t.Fatal("wrapper must not be wrapped twice")
	}
	// A definite final error that may succeed on retry keeps that (spec E3).
	rateLimited := &ServerError{Code: "rate_limited", Status: 429}
	if !withPriorUncertainty(rateLimited, true).(S2Error).IsRetryable() {
		t.Fatal("wrapper's IsRetryable differs from its final attempt error's")
	}
	if got := wrapped.(S2Error).RootCause(); got != definite {
		t.Fatalf("RootCause: got %v, want the final attempt error", got)
	}
	closed := newSessionClosedError(definite)
	if got := withPriorUncertainty(closed, true); got != closed {
		t.Fatalf("SessionClosedError must not be wrapped, got %v", got)
	}
}

// spec: r1 E5a, E5b, E5c, E6
func TestSessionClosedError(t *testing.T) {
	failure := &ServerError{Code: "unavailable", Status: 503}
	failed := newSessionClosedError(fmt.Errorf("wrapped: %w", failure))
	if failed.Failure() != failure || failed.RootCause() != failure {
		t.Fatalf("Failure and RootCause: got %v and %v, want %v", failed.Failure(), failed.RootCause(), failure)
	}
	// The wrapper is definite and not retryable, whatever its failure is.
	if !failed.HasNoSideEffects() || failed.IsRetryable() {
		t.Fatal("SessionClosedError must be definite and not retryable")
	}
	var s2Err *ServerError
	if errors.As(failed, &s2Err) {
		t.Fatalf("errors.As found the failure through the wrapper: %v", failed)
	}
	if newSessionClosedError(failed) != failed {
		t.Fatal("a SessionClosedError must not wrap another")
	}
	clean := newSessionClosedError(nil)
	if clean.Failure() != nil || clean.RootCause() != clean {
		t.Fatalf("clean close: got failure %v and root cause %v", clean.Failure(), clean.RootCause())
	}
}

func TestDecodeAPIError_RangeNotSatisfiableWithoutTailIsPlain(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantCode    string
		wantMessage string
	}{
		{name: "plain body", body: "custom range error", wantMessage: "custom range error"},
		{name: "empty body", body: "", wantMessage: "416"},
		{name: "partial tail", body: `{"tail":{"seq_num":1}}`, wantMessage: `{"tail":{"seq_num":1}}`},
		{name: "api error", body: `{"code":"x","message":"y"}`, wantCode: "x", wantMessage: "y"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := decodeAPIError(http.StatusRequestedRangeNotSatisfiable, []byte(tt.body))

			var rangeErr *ReadUnwrittenError
			if errors.As(err, &rangeErr) {
				t.Fatalf("expected plain ServerError, got ReadUnwrittenError with tail %v", rangeErr.Tail)
			}
			var s2Err *ServerError
			if !errors.As(err, &s2Err) {
				t.Fatalf("expected ServerError, got %T", err)
			}
			if s2Err.Status != http.StatusRequestedRangeNotSatisfiable || s2Err.Code != tt.wantCode || s2Err.Message != tt.wantMessage {
				t.Fatalf("expected status 416, code %q, message %q; got %d, %q, %q",
					tt.wantCode, tt.wantMessage, s2Err.Status, s2Err.Code, s2Err.Message)
			}
		})
	}
}

// spec: r1 E1, E3, E4, E4d
func TestSDKErrorClassification(t *testing.T) {
	tests := []struct {
		name          string
		err           S2Error
		retryable     bool
		noSideEffects bool
	}{
		{name: "validation", err: newValidationError("bad input"), noSideEffects: true},
		{name: "connect", err: &ConnectError{Message: "refused"}, retryable: true, noSideEffects: true},
		{name: "connection lost", err: makeConnectionLostError(errors.New("reset"), "test"), retryable: true},
		{name: "timeout", err: &TimeoutError{Message: "slow"}, retryable: true},
		{name: "protocol", err: makeProtocolError(errors.New("bad ack"), "test")},
		{name: "session closed", err: newSessionClosedError(nil), noSideEffects: true},
		{name: "aborted", err: newAbortedError(context.Canceled)},
		{name: "indefinite append", err: withPriorUncertainty(&ServerError{Code: "rate_limited", Status: 429}, true).(S2Error), retryable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err.IsRetryable() != tc.retryable || tc.err.HasNoSideEffects() != tc.noSideEffects {
				t.Fatalf("IsRetryable %v, HasNoSideEffects %v; want %v, %v", tc.err.IsRetryable(), tc.err.HasNoSideEffects(), tc.retryable, tc.noSideEffects)
			}
			// Only a ServerError carries a status or code.
			var serverErr *ServerError
			if errors.As(tc.err, &serverErr) {
				t.Fatalf("SDK error matched as a ServerError: %v", tc.err)
			}
			// Callers catch every SDK error with one type.
			var s2Err S2Error
			if !errors.As(fmt.Errorf("wrapped: %w", tc.err), &s2Err) || s2Err != tc.err {
				t.Fatalf("errors.As with S2Error did not find %v", tc.err)
			}
		})
	}
}

func TestS2Error_HasNoSideEffects(t *testing.T) {
	tests := []struct {
		name string
		err  *ServerError
		want bool
	}{
		{
			name: "server rate_limited",
			err:  &ServerError{Status: 429, Code: "rate_limited"},
			want: true,
		},
		{
			name: "server hot_server",
			err:  &ServerError{Status: 502, Code: "hot_server"},
			want: true,
		},
		{
			name: "server transaction_conflict",
			err:  &ServerError{Status: 409, Code: "transaction_conflict"},
			want: true,
		},
		{
			name: "server server_draining",
			err:  &ServerError{Status: 503, Code: "server_draining"},
			want: true,
		},
		{
			name: "server unavailable",
			err:  &ServerError{Status: 503, Code: "unavailable"},
			want: false,
		},
		{
			name: "server rate_limited status mismatch",
			err:  &ServerError{Status: 500, Code: "rate_limited"},
			want: false,
		},
		{
			name: "unknown server code",
			err:  &ServerError{Status: 429, Code: "unknown"},
			want: false,
		},
		{
			name: "generic retryable server error",
			err:  &ServerError{Status: 503},
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.HasNoSideEffects(); got != tt.want {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestS2Error_IsRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  *ServerError
		want bool
	}{
		{
			name: "server transaction_conflict",
			err:  &ServerError{Status: 409, Code: "transaction_conflict"},
			want: true,
		},
		{
			name: "server resource_already_exists",
			err:  &ServerError{Status: 409, Code: "resource_already_exists"},
			want: false,
		},
		{
			name: "server unknown code non-retryable status",
			err:  &ServerError{Status: 409, Code: "unknown"},
			want: false,
		},
		{
			name: "server unknown code retryable status",
			err:  &ServerError{Status: 503, Code: "unknown"},
			want: true,
		},
		{
			name: "server empty code retryable status",
			err:  &ServerError{Status: 500},
			want: true,
		},
		{
			name: "server invalid status mismatch falls back to status retryability",
			err:  &ServerError{Status: 500, Code: "invalid"},
			want: true,
		},
		{
			name: "server other",
			err:  &ServerError{Status: 500, Code: "other"},
			want: true,
		},
		{
			name: "status zero",
			err:  &ServerError{Status: 0},
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.IsRetryable(); got != tt.want {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestErrorCodesMatchSpec(t *testing.T) {
	specPath := filepath.Join("..", "s2-specs", "s2", "v1", "error-codes.json")
	raw, err := os.ReadFile(specPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("s2-specs submodule not checked out")
	}
	if err != nil {
		t.Fatalf("read error-codes.json: %v", err)
	}

	var spec struct {
		Codes []struct {
			Code        string `json:"code"`
			Status      int    `json:"status"`
			Retryable   bool   `json:"retryable"`
			SideEffects string `json:"side_effects"`
		} `json:"codes"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("unmarshal error-codes.json: %v", err)
	}

	seen := make(map[string]bool, len(spec.Codes))
	for _, want := range spec.Codes {
		seen[want.Code] = true
		wantNoSideEffects := want.SideEffects == "none"
		got, ok := errorCodes[want.Code]
		if !ok {
			t.Errorf("missing error code %q from s2-specs/s2/v1/error-codes.json", want.Code)
			continue
		}
		if got.status != want.Status || got.retryable != want.Retryable || got.noSideEffects != wantNoSideEffects {
			t.Errorf("code %q: got %+v, want status=%d retryable=%v noSideEffects=%v",
				want.Code, got, want.Status, want.Retryable, wantNoSideEffects)
		}
	}
	for code := range errorCodes {
		if !seen[code] {
			t.Errorf("extra error code %q not present in s2-specs/s2/v1/error-codes.json", code)
		}
	}
}

// spec: r1 E2a, E2b, E4e
func TestErrorVectors(t *testing.T) {
	vectorPath := filepath.Join("..", "s2-specs", "sdk", "vectors", "errors.json")
	raw, err := os.ReadFile(vectorPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("s2-specs submodule not checked out")
	}
	if err != nil {
		t.Fatalf("read error vectors: %v", err)
	}

	type errorExpect struct {
		Type                string `json:"type"`
		Status              int    `json:"status"`
		Code                string `json:"code"`
		Message             string `json:"message"`
		IsRetryable         bool   `json:"is_retryable"`
		HasNoSideEffects    bool   `json:"has_no_side_effects"`
		AssignableSeqNum    string `json:"assignable_seq_num"`
		CurrentFencingToken string `json:"current_fencing_token"`
		Tail                *struct {
			SeqNum    string `json:"seq_num"`
			Timestamp string `json:"timestamp"`
		} `json:"tail"`
		IfRepresentable *errorExpect `json:"if_representable"`
	}
	var doc struct {
		Cases []struct {
			Rule   string      `json:"rule"`
			Name   string      `json:"name"`
			Call   string      `json:"call"`
			Status int         `json:"status"`
			Body   string      `json:"body"`
			Expect errorExpect `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal error vectors: %v", err)
	}

	for _, tc := range doc.Cases {
		t.Run(tc.Rule+"/"+tc.Name, func(t *testing.T) {
			want := tc.Expect
			if want.IfRepresentable != nil {
				want = *want.IfRepresentable
			}
			gotErr := decodeAPIError(tc.Status, []byte(tc.Body))
			if tc.Call != "" {
				gotErr = streamOp(tc.Call, "b", "s", tc.Call == "read").fail(gotErr, 1)
			}
			var s2Err *ServerError
			if !errors.As(gotErr, &s2Err) {
				t.Fatalf("expected *ServerError, got %T", gotErr)
			}
			if s2Err.Status != want.Status {
				t.Errorf("status=%d, want %d", s2Err.Status, want.Status)
			}
			if s2Err.IsRetryable() != want.IsRetryable {
				t.Errorf("IsRetryable()=%v, want %v", s2Err.IsRetryable(), want.IsRetryable)
			}
			if hasNoSideEffects(gotErr) != want.HasNoSideEffects {
				t.Errorf("hasNoSideEffects()=%v, want %v", hasNoSideEffects(gotErr), want.HasNoSideEffects)
			}
			if s2Err.Code != want.Code {
				t.Errorf("code=%q, want %q", s2Err.Code, want.Code)
			}
			if s2Err.Message != want.Message {
				t.Errorf("message=%q, want %q", s2Err.Message, want.Message)
			}
			switch want.Type {
			case "SeqNumMismatchError":
				var seqErr *SeqNumMismatchError
				if !errors.As(gotErr, &seqErr) {
					t.Fatalf("expected *SeqNumMismatchError, got %T", gotErr)
				}
				wantSeq, _ := strconv.ParseUint(want.AssignableSeqNum, 10, 64)
				if seqErr.AssignableSeqNum != wantSeq {
					t.Errorf("AssignableSeqNum=%d, want %d", seqErr.AssignableSeqNum, wantSeq)
				}
			case "FencingTokenMismatchError":
				var fenceErr *FencingTokenMismatchError
				if !errors.As(gotErr, &fenceErr) {
					t.Fatalf("expected *FencingTokenMismatchError, got %T", gotErr)
				}
				if fenceErr.CurrentFencingToken != want.CurrentFencingToken {
					t.Errorf("CurrentFencingToken=%q, want %q", fenceErr.CurrentFencingToken, want.CurrentFencingToken)
				}
			case "ReadUnwrittenError":
				var rangeErr *ReadUnwrittenError
				if !errors.As(gotErr, &rangeErr) {
					t.Fatalf("expected *ReadUnwrittenError, got %T", gotErr)
				}
				wantSeq, _ := strconv.ParseUint(want.Tail.SeqNum, 10, 64)
				wantTS, _ := strconv.ParseUint(want.Tail.Timestamp, 10, 64)
				if rangeErr.Tail.SeqNum != wantSeq || rangeErr.Tail.Timestamp != wantTS {
					t.Errorf("Tail=%+v, want seq=%d ts=%d", rangeErr.Tail, wantSeq, wantTS)
				}
			}
		})
	}
}

func TestDecodeAPIError_InvalidUTF8BodyIsPlain(t *testing.T) {
	err := decodeAPIError(http.StatusPreconditionFailed, []byte("{\"fencing_token_mismatch\":\"\xff\"}"))

	var fenceErr *FencingTokenMismatchError
	if errors.As(err, &fenceErr) {
		t.Fatalf("expected a plain error, got FencingTokenMismatchError with token %q", fenceErr.CurrentFencingToken)
	}
	var s2Err *ServerError
	if !errors.As(err, &s2Err) || s2Err.Status != 412 || s2Err.Message != "412" {
		t.Fatalf("expected a plain 412 with message \"412\", got %v", err)
	}
}

// spec: r1 E2
func TestDecodeAPIErrorMatchesOnlyTheErrorObject(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		wantCode    string
		wantMessage string
	}{
		{"empty message", 429, `{"code":"rate_limited","message":""}`, "rate_limited", ""},
		{"no code", 503, `{"message":"boom"}`, "", `{"message":"boom"}`},
		{"null code", 503, `{"code":null,"message":"m"}`, "", `{"code":null,"message":"m"}`},
		{"other casing", 429, `{"Code":"rate_limited","Message":"m"}`, "", `{"Code":"rate_limited","Message":"m"}`},
		{"text body kept verbatim", 502, "  Bad Gateway\n", "", "  Bad Gateway\n"},
		{"blank body kept verbatim", 504, "  \n", "", "  \n"},
		{"empty body", 504, "", "", "504"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var serverErr *ServerError
			if !errors.As(decodeAPIError(tc.status, []byte(tc.body)), &serverErr) {
				t.Fatal("want a ServerError")
			}
			if serverErr.Code != tc.wantCode || serverErr.Message != tc.wantMessage {
				t.Fatalf("got code %q message %q, want code %q message %q", serverErr.Code, serverErr.Message, tc.wantCode, tc.wantMessage)
			}
		})
	}
}

func TestDecodeAPIErrorTypesA412OnlyWithOneCondition(t *testing.T) {
	body := `{"seq_num_mismatch":1,"fencing_token_mismatch":"t"}`
	err := decodeAPIError(http.StatusPreconditionFailed, []byte(body))
	var seqErr *SeqNumMismatchError
	var fenceErr *FencingTokenMismatchError
	if errors.As(err, &seqErr) || errors.As(err, &fenceErr) {
		t.Fatalf("got %T, want a plain ServerError", err)
	}
	var serverErr *ServerError
	if !errors.As(err, &serverErr) || serverErr.Status != http.StatusPreconditionFailed || serverErr.Message != body {
		t.Fatalf("got %v, want a 412 ServerError with the body as its message", err)
	}
}

// spec: r1 E7
func TestWrappedErrorMessagesNameTheCallOnce(t *testing.T) {
	session := streamOp("append_session", "b", "s", false)
	producer := streamOp("producer_submit", "b", "s", false)
	timeout := func(op opScope, attempts int) S2Error {
		return &TimeoutError{Message: "timed out", call: errorContext{op: op, attempts: attempts}}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "same call",
			err:  &SessionClosedError{failure: timeout(session, 1), call: errorContext{op: session}},
			want: "append_session (basin=b, stream=s): session closed: timed out",
		},
		{
			name: "same call with attempts",
			err:  &SessionClosedError{failure: timeout(session, 3), call: errorContext{op: session}},
			want: "append_session (basin=b, stream=s): session closed: after 3 attempts: timed out",
		},
		{
			name: "different call",
			err:  &SessionClosedError{failure: timeout(session, 1), call: errorContext{op: producer}},
			want: "producer_submit (basin=b, stream=s): session closed: append_session (basin=b, stream=s): timed out",
		},
		{
			name: "indefinite append in a closed session",
			err: &SessionClosedError{
				failure: &IndefiniteAppendError{finalAttemptError: timeout(session, 3), call: errorContext{op: session, attempts: 3}},
				call:    errorContext{op: session},
			},
			want: "append_session (basin=b, stream=s): session closed: after 3 attempts: append may have taken effect in an earlier attempt; final attempt failed: timed out",
		},
		{
			name: "indefinite append",
			err:  &IndefiniteAppendError{finalAttemptError: timeout(session, 3), call: errorContext{op: session, attempts: 3}},
			want: "append_session (basin=b, stream=s) after 3 attempts: append may have taken effect in an earlier attempt; final attempt failed: timed out",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// A 416 response is definite on a read call (because reads have no side
// effects) but indefinite on a side-effecting call; 416 tail decoding matches
// exact JSON keys case-sensitively.
//
// spec: r1 E4e, E2b
func TestHTTP416ClassificationAndExactKeyDecoding(t *testing.T) {
	raw := []byte(`{"tail":{"seq_num":42,"timestamp":1767996832000}}`)

	readErr := streamOp("read", "b", "s", true).fail(decodeAPIError(http.StatusRequestedRangeNotSatisfiable, raw), 1)
	if !hasNoSideEffects(readErr) {
		t.Fatal("416 on read should have HasNoSideEffects() == true")
	}
	appendErr := streamOp("append", "b", "s", false).fail(decodeAPIError(http.StatusRequestedRangeNotSatisfiable, raw), 1)
	if hasNoSideEffects(appendErr) {
		t.Fatal("416 on side-effecting append should have HasNoSideEffects() == false")
	}

	// Differently cased outer or inner keys must fall back to a plain ServerError.
	for _, bad := range []string{
		`{"TAIL":{"SEQ_NUM":42,"TIMESTAMP":1767996832000}}`,
		`{"tail":{"SEQ_NUM":42,"TIMESTAMP":1767996832000}}`,
	} {
		wrongCase := decodeAPIError(http.StatusRequestedRangeNotSatisfiable, []byte(bad))
		var unwritten *ReadUnwrittenError
		if errors.As(wrongCase, &unwritten) {
			t.Fatalf("%s: expected plain ServerError, got %+v", bad, unwritten)
		}
		var srvErr *ServerError
		if !errors.As(wrongCase, &srvErr) || srvErr.Status != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("%s: got %T (%v), want plain 416 ServerError", bad, wrongCase, wrongCase)
		}
	}
}

// Validation errors from constructors name the failing operation.
//
// spec: r1 E7
func TestConstructorValidationErrorsIncludeOperationName(t *testing.T) {
	t.Setenv(envAccessToken, "")
	t.Setenv(envAccountEndpoint, "a.s2.dev")
	t.Setenv(envBasinEndpoint, "")

	for _, tc := range []struct {
		name   string
		err    error
		prefix string
	}{
		{
			name: "New",
			err: func() error {
				_, err := New("", nil)
				return err
			}(),
			prefix: "new_client: ",
		},
		{
			name: "FromEnv",
			err: func() error {
				_, err := FromEnv(nil)
				return err
			}(),
			prefix: "from_env: ",
		},
		{
			name: "EndpointsFromEnv",
			err: func() error {
				_, err := EndpointsFromEnv()
				return err
			}(),
			prefix: "endpoints_from_env: ",
		},
		{
			name: "NewEncryptionKey",
			err: func() error {
				_, err := NewEncryptionKey("")
				return err
			}(),
			prefix: "new_encryption_key: ",
		},
		{
			name: "NewEncryptionKeyFromBytes",
			err: func() error {
				_, err := NewEncryptionKeyFromBytes(nil)
				return err
			}(),
			prefix: "new_encryption_key_from_bytes: ",
		},
		{
			name: "NewFenceCommandRecord",
			err: func() error {
				_, err := NewFenceCommandRecord(strings.Repeat("a", MaxFencingTokenLength+1), nil)
				return err
			}(),
			prefix: "new_fence_command_record: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var valErr *ValidationError
			if !errors.As(tc.err, &valErr) {
				t.Fatalf("got %T (%v), want ValidationError", tc.err, tc.err)
			}
			if !strings.HasPrefix(tc.err.Error(), tc.prefix) {
				t.Fatalf("Error() = %q, want prefix %q", tc.err.Error(), tc.prefix)
			}
		})
	}
}
