//go:build specvectors

package s2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type errorVector struct {
	vectorCase
	Call   string          `json:"call"`
	Status int             `json:"status"`
	Body   string          `json:"body"`
	Expect json.RawMessage `json:"expect"`
}

type errorExpect struct {
	Type                string             `json:"type"`
	Status              int                `json:"status"`
	Code                *string            `json:"code"`
	Message             string             `json:"message"`
	IsRetryable         bool               `json:"is_retryable"`
	HasNoSideEffects    bool               `json:"has_no_side_effects"`
	AssignableSeqNum    *vectorNumber      `json:"assignable_seq_num"`
	CurrentFencingToken *string            `json:"current_fencing_token"`
	Tail                *readStatePosition `json:"tail"`
}

// spec: r1 C8, E2, E4a, E4b, E4c, F4
func TestSpecVectorsErrors(t *testing.T) {
	runVectors(t, "errors.json", func(t *testing.T, c errorVector) {
		var want errorExpect
		if err := json.Unmarshal(representable(c.Expect), &want); err != nil {
			t.Fatalf("unexpected expect: %s", c.Expect)
		}

		client, rec := newRecordingClient(t)
		rec.respond = func() *http.Response {
			header := http.Header{}
			if c.Status >= 300 && c.Status < 400 {
				// A followed redirect shows up as a second request.
				header.Set("Location", "http://elsewhere.invalid/")
			}
			return &http.Response{StatusCode: c.Status, Header: header, Body: io.NopCloser(strings.NewReader(c.Body))}
		}
		stream := client.Basin("my-basin").Stream("s")
		var err error
		switch c.Call {
		case "append":
			_, err = stream.Append(context.Background(), &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		case "read":
			_, err = stream.Read(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0)})
		default:
			t.Fatalf("unknown call %q", c.Call)
		}
		if sent := len(rec.take()); sent != 1 {
			t.Errorf("sent %d requests, want 1", sent)
		}
		if err == nil {
			t.Fatal("got no error")
		}
		checkServerError(t, err, want.Type, want.Status, want.Code, &want.Message)

		var s2Err *ServerError
		if got := errors.As(err, &s2Err) && s2Err.IsRetryable(); got != want.IsRetryable {
			t.Errorf("is_retryable: got %t, want %t", got, want.IsRetryable)
		}
		if got := hasNoSideEffects(err); got != want.HasNoSideEffects {
			t.Errorf("has_no_side_effects: got %t, want %t", got, want.HasNoSideEffects)
		}

		var seqNum *SeqNumMismatchError
		if want.AssignableSeqNum != nil && errors.As(err, &seqNum) {
			if got, want := seqNum.AssignableSeqNum, want.AssignableSeqNum.uint64Value(t); got != want {
				t.Errorf("assignable_seq_num: got %d, want %d", got, want)
			}
		}
		var token *FencingTokenMismatchError
		if want.CurrentFencingToken != nil && errors.As(err, &token) {
			if got, want := token.CurrentFencingToken, *want.CurrentFencingToken; got != want {
				t.Errorf("current_fencing_token: got %q, want %q", got, want)
			}
		}
		var unwritten *ReadUnwrittenError
		if want.Tail != nil && errors.As(err, &unwritten) {
			if got, want := fmtPosition(&unwritten.Tail), fmtPosition(want.Tail.position(t)); got != want {
				t.Errorf("tail: got %s, want %s", got, want)
			}
		}
	})
}

// checkServerError checks an error's spec type and, for errors carrying an
// HTTP status, its status, code (nil for none) and raw message.
func checkServerError(t *testing.T, err error, wantType string, wantStatus int, wantCode, wantMessage *string) {
	t.Helper()
	if got := errorKind(err); got != wantType {
		t.Errorf("type: got %s, want %s", got, wantType)
	}
	if wantStatus == 0 {
		return
	}
	var s2Err *ServerError
	if !errors.As(err, &s2Err) {
		t.Errorf("status: got none, want %d", wantStatus)
		return
	}
	if s2Err.Status != wantStatus {
		t.Errorf("status: got %d, want %d", s2Err.Status, wantStatus)
	}
	gotCode, code := unsetLabel, unsetLabel
	if s2Err.Code != "" {
		gotCode = s2Err.Code
	}
	if wantCode != nil {
		code = *wantCode
	}
	if gotCode != code {
		t.Errorf("code: got %s, want %s", gotCode, code)
	}
	if wantMessage != nil && s2Err.Message != *wantMessage {
		t.Errorf("message: got %q, want %q", s2Err.Message, *wantMessage)
	}
}
