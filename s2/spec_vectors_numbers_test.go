//go:build specvectors

package s2

import (
	"context"
	"testing"
	"time"
)

type numberVector struct {
	Rule   string        `json:"rule"`
	Field  string        `json:"field"`
	Value  *vectorNumber `json:"value"`
	Millis *vectorNumber `json:"millis"`
	Expect string        `json:"expect"`
}

func (c numberVector) label() string {
	if c.Millis != nil {
		return c.Rule + " " + c.Field + "=" + string(*c.Millis) + "ms"
	}
	return c.Rule + " " + c.Field + "=" + string(*c.Value)
}

// spec: r1 A2d, A2e, C2, D5, R2
func TestSpecVectorsNumbers(t *testing.T) {
	runVectors(t, "numbers.json", func(t *testing.T, c numberVector) {
		ctx := context.Background()
		client, rec := newRecordingClient(t)
		stream := client.Basin("my-basin").Stream("s")
		// Reaching a call means the value was expressible, and
		// valid_if_representable means valid for every expressible value.
		want := c.Expect
		if want == "valid_if_representable" {
			want = outcomeValid
		}

		appendOne := func(input *AppendInput) {
			_, err := stream.Append(ctx, input)
			expectOutcome(t, "Append", sendOutcome(err, rec), want)
		}
		read := func(opts *ReadOptions) {
			_, err := stream.Read(ctx, opts)
			expectOutcome(t, "Read", sendOutcome(err, rec), want)
		}
		construct := func(opts *ClientOptions) {
			_, err := New("token", opts)
			expectOutcome(t, "New", openOutcome(err), want)
		}
		batcher := func(opts *BatchingOptions) {
			err := catchPanic(func() { NewBatcher(ctx, opts).Close() })
			expectOutcome(t, "NewBatcher", openOutcome(err), want)
		}

		zero := (c.Millis != nil && *c.Millis == "0") || (c.Value != nil && *c.Value == "0")
		switch c.Field {
		case "client.connection_timeout", "client.request_timeout", "client.max_attempts":
			if zero {
				t.Skip("a zero Go option leaves the setting at its default, so zero can't be passed")
			}
		}

		switch c.Field {
		case "record.timestamp":
			v := c.Value.uint64Value(t)
			appendOne(&AppendInput{Records: []AppendRecord{{Body: []byte("x"), Timestamp: &v}}})
		case "append.match_seq_num":
			v := c.Value.uint64Value(t)
			appendOne(&AppendInput{Records: []AppendRecord{{Body: []byte("x")}}, MatchSeqNum: &v})
		case "trim.seq_num":
			appendOne(&AppendInput{Records: []AppendRecord{NewTrimCommandRecord(c.Value.uint64Value(t), nil)}})

		case "read.start.seq_num":
			v := c.Value.uint64Value(t)
			read(&ReadOptions{SeqNum: &v})
		case "read.start.timestamp":
			v := c.Value.uint64Value(t)
			read(&ReadOptions{Timestamp: &v})
		case "read.start.tail_offset":
			v := c.Value.intValue(t, "ReadOptions.TailOffset", 64, want == outcomeValid)
			read(&ReadOptions{TailOffset: &v})
		case "read.stop.count":
			v := c.Value.uint64Value(t)
			read(&ReadOptions{Count: &v})
		case "read.stop.bytes":
			v := c.Value.uint64Value(t)
			read(&ReadOptions{Bytes: &v})
		case "read.stop.until":
			v := c.Value.uint64Value(t)
			read(&ReadOptions{Until: &v})
		case "read.stop.wait":
			v := int32(c.Millis.wholeSeconds(t).intValue(t, "ReadOptions.Wait", 32, want == outcomeValid))
			read(&ReadOptions{Wait: &v})

		case "read_session.stop.count", "read_session.stop.bytes":
			v := c.Value.uint64Value(t)
			opts := &ReadOptions{Count: &v}
			if c.Field == "read_session.stop.bytes" {
				opts = &ReadOptions{Bytes: &v}
			}
			session, err := stream.ReadSession(ctx, opts)
			if session != nil {
				_ = session.Close()
			}
			expectOutcome(t, "ReadSession", openOutcome(err), want)

		case "stream_config.retention_age", "stream_config.delete_on_empty.min_age":
			secs := c.Millis.wholeSeconds(t).intValue(t, "StreamConfig seconds", 64, want == outcomeValid)
			config := &StreamConfig{RetentionPolicy: &RetentionPolicy{Age: &secs}}
			if c.Field == "stream_config.delete_on_empty.min_age" {
				config = &StreamConfig{DeleteOnEmpty: &DeleteOnEmptyConfig{MinAgeSecs: &secs}}
			}
			_, err := client.Basin("my-basin").Streams.Create(ctx, CreateStreamArgs{Stream: "s", Config: config})
			expectOutcome(t, "Streams.Create", sendOutcome(err, rec), want)

		case "client.connection_timeout":
			construct(&ClientOptions{ConnectionTimeout: c.Millis.millis(t)})
		case "client.request_timeout":
			construct(&ClientOptions{RequestTimeout: c.Millis.millis(t)})
		case "client.max_attempts":
			attempts := int(c.Value.intValue(t, "RetryConfig.MaxAttempts", 64, want == outcomeValid))
			construct(&ClientOptions{RetryConfig: &RetryConfig{MaxAttempts: attempts}})
		case "client.min_base_delay":
			construct(&ClientOptions{RetryConfig: &RetryConfig{MinBaseDelay: Ptr(c.Millis.millis(t)), MaxBaseDelay: Ptr(time.Second)}})
		case "client.max_base_delay":
			construct(&ClientOptions{RetryConfig: &RetryConfig{MinBaseDelay: Ptr(time.Duration(0)), MaxBaseDelay: Ptr(c.Millis.millis(t))}})

		case "session.max_unacked_bytes":
			session, err := stream.AppendSession(ctx, &AppendSessionOptions{MaxInflightBytes: c.Value.uint64Value(t)})
			if session != nil {
				_ = session.Close()
			}
			expectOutcome(t, "AppendSession", openOutcome(err), want)
		case "producer.max_unacked_bytes":
			session, err := stream.AppendSession(ctx, &AppendSessionOptions{MaxInflightBytes: c.Value.uint64Value(t)})
			if session != nil {
				_ = NewProducer(ctx, NewBatcher(ctx, nil), session).Close()
				_ = session.Close()
			}
			expectOutcome(t, "AppendSession for NewProducer", openOutcome(err), want)

		case "batching.linger":
			batcher(&BatchingOptions{Linger: c.Millis.millis(t)})
		case "batching.max_batch_records":
			batcher(&BatchingOptions{MaxRecords: int(c.Value.intValue(t, "BatchingOptions.MaxRecords", 64, want == outcomeValid))})
		case "batching.max_batch_bytes":
			batcher(&BatchingOptions{MaxMeteredBytes: c.Value.uint64Value(t)})
		case "batching.match_seq_num":
			v := c.Value.uint64Value(t)
			batcher(&BatchingOptions{MatchSeqNum: &v})

		default:
			t.Fatalf("unknown field %s", c.Field)
		}
	})
}
