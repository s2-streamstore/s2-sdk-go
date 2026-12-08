package s2

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

type batchViewState struct {
	records  []uint64
	tail     *StreamPosition
	next     uint64
	caughtUp bool
	open     bool
}

func (s *ReadBatchSession) state(t *testing.T, batch *ReadBatch) batchViewState {
	t.Helper()
	next, ok := s.NextSeqNum()
	if !ok {
		t.Fatal("next seq_num unknown after a batch")
	}
	records := make([]uint64, 0, len(batch.Records))
	for _, record := range batch.Records {
		records = append(records, record.SeqNum)
	}
	return batchViewState{records: records, tail: batch.Tail, next: next, caughtUp: s.IsCaughtUp(), open: s.IsOpen()}
}

func (s batchViewState) equal(o batchViewState) bool {
	sameTail := (s.tail == nil) == (o.tail == nil) && (s.tail == nil || *s.tail == *o.tail)
	return slices.Equal(s.records, o.records) && sameTail && s.next == o.next && s.caughtUp == o.caughtUp && s.open == o.open
}

// Each batch is returned whole and heartbeats are not returned. After each
// batch, the session's state is what a ReadSession has after returning the
// batch's last record, and a batch that uses up Count closes the session as
// it is returned.
//
// spec: r1 R6a, R7, R10c
func TestReadBatchSessionReturnsServerBatches(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 0}, {SeqNum: 1}, {SeqNum: 2}}))
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 3}))
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 3}, {SeqNum: 4}}, &pb.StreamPosition{SeqNum: 5, Timestamp: 7}))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadBatchSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0), Count: Uint64(5)})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var got []batchViewState
	for session.Next() {
		got = append(got, session.state(t, session.Batch()))
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
	want := []batchViewState{
		{records: []uint64{0, 1, 2}, next: 3, open: true},
		{records: []uint64{3, 4}, tail: &StreamPosition{SeqNum: 5, Timestamp: 7}, next: 5, caughtUp: true, open: false},
	}
	if !slices.EqualFunc(got, want, batchViewState.equal) {
		t.Fatalf("got batches %+v, want %+v", got, want)
	}
	if rt.calls != 1 {
		t.Fatalf("expected one request, got %d", rt.calls)
	}
}

// UntilCaughtUp returns batches until the session is caught up, here by a
// heartbeat, and leaves the session open for Next. A loop that ends the
// session on an error yields that error once.
//
// spec: r1 R6a, R8, R8a, R8b, R9c
func TestReadBatchSessionUntilCaughtUp(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}, {SeqNum: 1}}, &pb.StreamPosition{SeqNum: 4}))
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 2}}, &pb.StreamPosition{SeqNum: 4}))
	body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 3}}))
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 4}))
	body.Write(buildReadBatchFrame(t, []*pb.SequencedRecord{{SeqNum: 4}}))
	body.Write(internalframing.CreateFrameWithStatus(
		[]byte(`{"message":"bad read","code":"BAD_READ"}`), true, internalframing.CompressionNone, http.StatusBadRequest))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadBatchSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0)})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	collect := func() ([][]uint64, []error) {
		var batches [][]uint64
		var errs []error
		for batch, err := range session.UntilCaughtUp() {
			if err != nil {
				errs = append(errs, err)
				continue
			}
			var records []uint64
			for _, record := range batch.Records {
				records = append(records, record.SeqNum)
			}
			batches = append(batches, records)
		}
		return batches, errs
	}
	equal := func(a, b [][]uint64) bool { return slices.EqualFunc(a, b, slices.Equal[[]uint64]) }

	// Breaking out after the first batch loses nothing: the next loop goes on
	// with the second batch.
	for batch, err := range session.UntilCaughtUp() {
		if err != nil || batch.Records[0].SeqNum != 0 {
			t.Fatalf("expected the batch at 0, got %+v, %v", batch, err)
		}
		break
	}
	if got, errs := collect(); !equal(got, [][]uint64{{2}, {3}}) || errs != nil {
		t.Fatalf("expected batches [[2] [3]] until caught up, got %v %v", got, errs)
	}
	if got, errs := collect(); got != nil || errs != nil {
		t.Fatalf("expected nothing once caught up, got %v %v", got, errs)
	}
	if !session.Next() || session.Batch().Records[0].SeqNum != 4 || !session.IsOpen() {
		t.Fatalf("expected Next to return the batch at 4 with the session open, err=%v", session.Err())
	}

	var s2Err *ServerError
	got, errs := collect()
	if got != nil || len(errs) != 1 || !errors.As(errs[0], &s2Err) || s2Err.Code != "BAD_READ" {
		t.Fatalf("expected the BAD_READ error once, got %v %v", got, errs)
	}
	if got, errs := collect(); got != nil || errs != nil {
		t.Fatalf("expected a later loop to yield nothing, got %v %v", got, errs)
	}
	if !errors.As(session.Err(), &s2Err) {
		t.Fatalf("expected Err to return the BAD_READ error, got %v", session.Err())
	}
}
