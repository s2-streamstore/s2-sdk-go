//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
)

type recordVector struct {
	vectorCase
	Record *struct {
		BodyHex string      `json:"body_hex"`
		BodyLen int         `json:"body_len"`
		Headers [][2]string `json:"headers"`
	} `json:"record"`
	Batch *struct {
		Count       int           `json:"count"`
		BodyLen     int           `json:"body_len"`
		MatchSeqNum *vectorNumber `json:"match_seq_num"`
	} `json:"batch"`
	FencingToken *string `json:"fencing_token"`
	Fence        *struct {
		Token     string        `json:"token"`
		Timestamp *vectorNumber `json:"timestamp"`
	} `json:"fence"`
	Trim *struct {
		SeqNum    vectorNumber  `json:"seq_num"`
		Timestamp *vectorNumber `json:"timestamp"`
	} `json:"trim"`
	IsCommandRecord *struct {
		Headers [][2]string `json:"headers"`
	} `json:"is_command_record"`
	Expect json.RawMessage `json:"expect"`
}

// expectedOutcome reads an outcome string, taking the if_representable branch
// because a uint64 represents every value these cases derive.
func (c recordVector) expectedOutcome(t *testing.T) string {
	t.Helper()
	var s string
	if json.Unmarshal(c.Expect, &s) == nil {
		return s
	}
	var branches struct {
		IfRepresentable string `json:"if_representable"`
	}
	if err := json.Unmarshal(c.Expect, &branches); err != nil || branches.IfRepresentable == "" {
		t.Fatalf("unexpected expect: %s", c.Expect)
	}
	return branches.IfRepresentable
}

// spec: r1 A2a, A2b, A2c, A2e, D2, D3
func TestSpecVectorsRecords(t *testing.T) {
	runVectors(t, "records.json", func(t *testing.T, c recordVector) {
		appendOutcome := func(input *AppendInput) string {
			client, rec := newRecordingClient()
			_, err := client.Basin("my-basin").Stream("s").Append(context.Background(), input)
			return sendOutcome(err, rec)
		}

		switch {
		case c.Record != nil:
			body := mustHex(t, c.Record.BodyHex)
			if c.Record.BodyLen > 0 {
				body = make([]byte, c.Record.BodyLen)
			}
			record := AppendRecord{Body: body, Headers: hexHeaders(t, c.Record.Headers)}
			var metered struct {
				MeteredBytes *uint64 `json:"metered_bytes"`
			}
			if json.Unmarshal(c.Expect, &metered) == nil && metered.MeteredBytes != nil {
				if got := MeteredPayloadBytes(record); got != *metered.MeteredBytes {
					t.Errorf("MeteredPayloadBytes: got %d, want %d", got, *metered.MeteredBytes)
				}
				return
			}
			expectOutcome(t, "Append", appendOutcome(&AppendInput{Records: []AppendRecord{record}}), c.expectedOutcome(t))

		case c.Batch != nil:
			input := &AppendInput{Records: make([]AppendRecord, c.Batch.Count)}
			for i := range input.Records {
				input.Records[i] = AppendRecord{Body: make([]byte, c.Batch.BodyLen)}
			}
			if c.Batch.MatchSeqNum != nil {
				v := c.Batch.MatchSeqNum.uint64Value(t)
				input.MatchSeqNum = &v
			}
			expectOutcome(t, "Append", appendOutcome(input), c.expectedOutcome(t))

		case c.FencingToken != nil:
			input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}, FencingToken: c.FencingToken}
			expectOutcome(t, "Append", appendOutcome(input), c.expectedOutcome(t))

		case c.Fence != nil:
			record := NewFenceCommandRecord(c.Fence.Token, c.Fence.Timestamp.optionalUint64(t))
			expectCommandRecord(t, record, c.Expect)

		case c.Trim != nil:
			record := NewTrimCommandRecord(c.Trim.SeqNum.uint64Value(t), c.Trim.Timestamp.optionalUint64(t))
			expectCommandRecord(t, record, c.Expect)

		case c.IsCommandRecord != nil:
			var want bool
			if err := json.Unmarshal(c.Expect, &want); err != nil {
				t.Fatalf("unexpected expect: %s", c.Expect)
			}
			record := SequencedRecord{Headers: hexHeaders(t, c.IsCommandRecord.Headers)}
			if got := record.IsCommandRecord(); got != want {
				t.Errorf("IsCommandRecord: got %v, want %v", got, want)
			}

		default:
			t.Fatal("unrecognized case")
		}
	})
}

func (n *vectorNumber) optionalUint64(t *testing.T) *uint64 {
	t.Helper()
	if n == nil {
		return nil
	}
	v := n.uint64Value(t)
	return &v
}

func expectCommandRecord(t *testing.T, record AppendRecord, expect json.RawMessage) {
	t.Helper()
	var branches struct {
		IfRepresentable json.RawMessage `json:"if_representable"`
	}
	if json.Unmarshal(expect, &branches) == nil && branches.IfRepresentable != nil {
		expect = branches.IfRepresentable
	}
	var want struct {
		Headers   [][2]string   `json:"headers"`
		BodyHex   string        `json:"body_hex"`
		Timestamp *vectorNumber `json:"timestamp"`
	}
	if err := json.Unmarshal(expect, &want); err != nil {
		t.Fatalf("unexpected expect: %s", expect)
	}
	wantHeaders := hexHeaders(t, want.Headers)
	if len(record.Headers) != len(wantHeaders) {
		t.Fatalf("headers: got %d, want %d", len(record.Headers), len(wantHeaders))
	}
	for i, h := range record.Headers {
		if !bytes.Equal(h.Name, wantHeaders[i].Name) || !bytes.Equal(h.Value, wantHeaders[i].Value) {
			t.Errorf("header %d: got %q=%q, want %q=%q", i, h.Name, h.Value, wantHeaders[i].Name, wantHeaders[i].Value)
		}
	}
	if got := hex.EncodeToString(record.Body); got != want.BodyHex {
		t.Errorf("body: got %s, want %s", got, want.BodyHex)
	}
	if got, wantTS := fmtTimestamp(record.Timestamp), fmtTimestamp(want.Timestamp.optionalUint64(t)); got != wantTS {
		t.Errorf("timestamp: got %s, want %s", got, wantTS)
	}
}

func fmtTimestamp(ts *uint64) string {
	if ts == nil {
		return "none"
	}
	return fmt.Sprint(*ts)
}
