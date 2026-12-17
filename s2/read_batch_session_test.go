package s2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// batchViewState is a batch and the session's state after returning it.
type batchViewState struct {
	records  []uint64
	tail     string // the batch's own tail
	lastTail string // the session's LastObservedTail
	next     uint64
	caughtUp bool
	open     bool
}

func batchState(t *testing.T, s *ReadBatchSession) batchViewState {
	t.Helper()
	next, ok := s.NextSeqNum()
	if !ok {
		t.Fatal("next seq_num unknown after a batch")
	}
	batch := s.Batch()
	records := make([]uint64, 0, len(batch.Records))
	for _, record := range batch.Records {
		records = append(records, record.SeqNum)
	}
	return batchViewState{
		records:  records,
		tail:     positionString(batch.Tail),
		lastTail: positionString(s.LastObservedTail()),
		next:     next,
		caughtUp: s.IsCaughtUp(),
		open:     s.IsOpen(),
	}
}

func positionString(pos *StreamPosition) string {
	if pos == nil {
		return "nil"
	}
	return fmt.Sprintf("{%d, %d}", pos.SeqNum, pos.Timestamp)
}

func (s batchViewState) equal(o batchViewState) bool {
	return slices.Equal(s.records, o.records) && s.tail == o.tail && s.lastTail == o.lastTail &&
		s.next == o.next && s.caughtUp == o.caughtUp && s.open == o.open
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
	session, err := newFrameServedStreamClient(rt).ReadBatchSession(context.Background(), &ReadOptions{Start: ReadFromSeqNum(0), Count: new(uint64(5))})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var got []batchViewState
	for session.Next() {
		got = append(got, batchState(t, session))
	}
	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
	tail := positionString(&StreamPosition{SeqNum: 5, Timestamp: 7})
	want := []batchViewState{
		{records: []uint64{0, 1, 2}, tail: "nil", lastTail: "nil", next: 3, open: true},
		{records: []uint64{3, 4}, tail: tail, lastTail: tail, next: 5, caughtUp: true, open: false},
	}
	if !slices.EqualFunc(got, want, batchViewState.equal) {
		t.Fatalf("got batches %+v, want %+v", got, want)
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
		if err != nil || len(batch.Records) != 2 || batch.Records[0].SeqNum != 0 || batch.Records[1].SeqNum != 1 {
			t.Fatalf("expected the batch [0 1], got %+v, %v", batch, err)
		}
		break
	}
	if got, errs := collect(); !equal(got, [][]uint64{{2}, {3}}) || errs != nil {
		t.Fatalf("expected batches [[2] [3]] until caught up, got %v %v", got, errs)
	}
	if got, errs := collect(); got != nil || errs != nil {
		t.Fatalf("expected nothing once caught up, got %v %v", got, errs)
	}
	if !session.Next() || len(session.Batch().Records) != 1 || session.Batch().Records[0].SeqNum != 4 || !session.IsOpen() {
		t.Fatalf("expected Next to return the batch at 4 with the session open, err=%v", session.Err())
	}

	var s2Err *ServerError
	got, errs := collect()
	if got != nil || len(errs) != 1 || !errors.As(errs[0], &s2Err) || s2Err.Code != "BAD_READ" {
		t.Fatalf("expected the BAD_READ error once, got %v %v", got, errs)
	}
	if !strings.HasPrefix(errs[0].Error(), "read_batch_session (") {
		t.Fatalf("expected error message to name read_batch_session, got %q", errs[0].Error())
	}
	// Every later pull fails with the same error (spec R9c).
	if later, laterErrs := collect(); later != nil || len(laterErrs) != 1 || laterErrs[0] != errs[0] {
		t.Fatalf("expected a later loop to yield the same error, got %v %v", later, laterErrs)
	}
	if session.Next() || session.Err() != errs[0] {
		t.Fatalf("expected Next to fail with the yielded error, got %v", session.Err())
	}
}

// spec: r1 R6d
func TestReadBatchSessionEventsYieldHeartbeatsBetweenBatches(t *testing.T) {
	var body bytes.Buffer
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 0}, {SeqNum: 1}}, &pb.StreamPosition{SeqNum: 2}))
	body.Write(buildReadBatchFrameWithTail(t, nil, &pb.StreamPosition{SeqNum: 2, Timestamp: 20}))
	body.Write(buildReadBatchFrameWithTail(t, []*pb.SequencedRecord{{SeqNum: 2, Timestamp: 20}}, nil))
	rt := &staticStatusRoundTripper{status: http.StatusOK, body: body.Bytes()}
	session, err := newFrameServedStreamClient(rt).ReadBatchSession(context.Background(), &ReadOptions{Wait: new(uint32(0))})
	if err != nil {
		t.Fatalf("open read batch session: %v", err)
	}
	defer session.Close()

	got := make([]string, 0, 3)
	for event, err := range session.Events() {
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		if tail := event.Heartbeat; tail != nil {
			got = append(got, fmt.Sprintf("heartbeat %d/%d", tail.SeqNum, tail.Timestamp))
			continue
		}
		got = append(got, fmt.Sprintf("batch of %d", len(event.Batch.Records)))
		if len(got) == 3 {
			break
		}
	}
	if want := []string{"batch of 2", "heartbeat 2/20", "batch of 1"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}
