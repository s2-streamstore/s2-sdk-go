package s2

import (
	"errors"
	"testing"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"google.golang.org/protobuf/proto"
)

type fakeAppendSession struct {
	nextSeq   uint64
	submitErr error
}

func (f *fakeAppendSession) Submit(input *AppendInput) (*SubmitFuture, error) {
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	batchSize := len(input.Records)
	start := f.nextSeq
	f.nextSeq += uint64(batchSize)

	ack := &AppendAck{
		Start: StreamPosition{SeqNum: start},
		End:   StreamPosition{SeqNum: start + uint64(batchSize)},
		Tail:  StreamPosition{SeqNum: start + uint64(batchSize)},
	}

	ticketCh := make(chan *BatchSubmitTicket, 1)
	errCh := make(chan error, 1)
	ackCh := make(chan *inflightResult, 1)

	ticketCh <- &BatchSubmitTicket{ackCh: ackCh}
	go func() {
		ackCh <- &inflightResult{ack: ack}
		close(ackCh)
	}()

	return &SubmitFuture{ticketCh: ticketCh, errCh: errCh}, nil
}

func (f *fakeAppendSession) Close() error {
	return nil
}

var testEndpoints = &Endpoints{Account: "http://account.test", Basin: "http://basin.test"}

func newTestClient(t testing.TB, opts *ClientOptions) *Client {
	t.Helper()
	client, err := New("token", opts)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

// isAborted reports whether err is an *AbortedError around want (spec T8).
func isAborted(err, want error) bool {
	var aborted *AbortedError
	return errors.As(err, &aborted) && errors.Is(err, want)
}

// oneRecordAck is a valid ack for a batch of one record at seq_num 0.
func oneRecordAck() *pb.AppendAck {
	return &pb.AppendAck{Start: &pb.StreamPosition{}, End: &pb.StreamPosition{SeqNum: 1}, Tail: &pb.StreamPosition{SeqNum: 1}}
}

func oneRecordAckBody(t testing.TB) []byte {
	t.Helper()
	data, err := proto.Marshal(oneRecordAck())
	if err != nil {
		t.Fatalf("marshal ack: %v", err)
	}
	return data
}
