//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"google.golang.org/protobuf/proto"
)

const outcomeProtocol = "ProtocolError"

type ackPosition struct {
	SeqNum    vectorNumber `json:"seq_num"`
	Timestamp vectorNumber `json:"timestamp"`
}

type ackPositions struct {
	Start *ackPosition `json:"start"`
	End   *ackPosition `json:"end"`
	Tail  *ackPosition `json:"tail"`
}

type ackVector struct {
	vectorCase
	RecordCount int             `json:"record_count"`
	MatchSeqNum *vectorNumber   `json:"match_seq_num"`
	HasInFlight *bool           `json:"has_in_flight"`
	PrevAck     *ackPositions   `json:"prev_ack"`
	Ack         ackPositions    `json:"ack"`
	Expect      json.RawMessage `json:"expect"`
}

// spec: r1 A1, D4
func TestSpecVectorsAcks(t *testing.T) {
	runVectors(t, "acks.json", func(t *testing.T, c ackVector) {
		// A uint64 represents every value in these cases.
		want := expectString(t, c.Expect)
		if c.HasInFlight != nil && !*c.HasInFlight {
			t.Fatal("not run yet: an ack with nothing in flight needs the append session runner to observe the session failing")
		}
		if c.PrevAck == nil {
			expectOutcome(t, "Append", unaryAckOutcome(t, c), want)
		}
		expectOutcome(t, "AppendSession", sessionAckOutcome(t, c), want)
	})
}

func unaryAckOutcome(t *testing.T, c ackVector) string {
	t.Helper()
	body, err := proto.Marshal(&pb.AppendAck{
		Start: c.Ack.Start.proto(t),
		End:   c.Ack.End.proto(t),
		Tail:  c.Ack.Tail.proto(t),
	})
	if err != nil {
		t.Fatalf("marshal ack: %v", err)
	}
	client, rec := newRecordingClient(t)
	rec.respond = func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/protobuf"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}
	}
	input := &AppendInput{Records: make([]AppendRecord, c.RecordCount), MatchSeqNum: c.MatchSeqNum.optionalUint64(t)}
	_, err = client.Basin("my-basin").Stream("s").Append(context.Background(), input)
	return ackOutcome(err)
}

// sessionAckOutcome sends the batch on an append session and answers it with
// the case's ack, after first settling a batch with prev_ack when there is one.
func sessionAckOutcome(t *testing.T, c ackVector) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	retry := &RetryConfig{MaxAttempts: 1}
	stream := newTestStreamClientForAppend(retry)
	written := make(chan struct{}, 1)
	transports := make(chan *transportAppendSession, 1)
	stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
		transport := newTransportSession(stream, &signalWriteCloser{signal: written})
		transports <- transport
		return transport, nil
	}
	session, err := stream.AppendSession(ctx, &AppendSessionOptions{RetryConfig: retry})
	if err != nil {
		t.Fatalf("AppendSession: %v", err)
	}
	defer session.Close()

	var transport *transportAppendSession
	submit := func(count int, matchSeqNum *uint64) *BatchSubmitTicket {
		future, err := session.Submit(&AppendInput{Records: make([]AppendRecord, count), MatchSeqNum: matchSeqNum})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ticket, err := future.Wait(ctx)
		if err != nil {
			t.Fatalf("Submit wait: %v", err)
		}
		select {
		case <-written:
		case <-ctx.Done():
			t.Fatal("batch was never written")
		}
		if transport == nil {
			transport = <-transports
		}
		return ticket
	}

	if c.PrevAck != nil {
		prev := c.PrevAck.appendAck(t)
		ticket := submit(int(prev.End.SeqNum-prev.Start.SeqNum), nil)
		transport.acksCh <- prev
		if _, err := ticket.Ack(ctx); err != nil {
			t.Fatalf("prev_ack: %v", err)
		}
	}
	ticket := submit(c.RecordCount, c.MatchSeqNum.optionalUint64(t))
	transport.acksCh <- c.Ack.appendAck(t)
	_, err = ticket.Ack(ctx)
	return ackOutcome(err)
}

func ackOutcome(err error) string {
	switch {
	case err == nil:
		return outcomeValid
	case isProtocolError(err):
		return outcomeProtocol
	default:
		return "error: " + err.Error()
	}
}

func (p *ackPosition) proto(t *testing.T) *pb.StreamPosition {
	t.Helper()
	if p == nil {
		return nil
	}
	return &pb.StreamPosition{SeqNum: p.SeqNum.uint64Value(t), Timestamp: p.Timestamp.uint64Value(t)}
}

// appendAck builds the ack a session receives once the transport has decoded
// it, where an absent position is already a zero position.
func (a *ackPositions) appendAck(t *testing.T) *AppendAck {
	t.Helper()
	return convertPbAppendAck(&pb.AppendAck{Start: a.Start.proto(t), End: a.End.proto(t), Tail: a.Tail.proto(t)})
}
