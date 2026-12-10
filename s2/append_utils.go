package s2

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	defaultMaxInflightBytes = 5 * 1024 * 1024 // 5 MiB
	minInflightBytes        = 1 * 1024 * 1024 // 1 MiB
)

// submitFuture is a batch waiting for capacity in submit order.
type submitFuture struct {
	ticketCh <-chan *Ticket
	errCh    <-chan error
	// state decides whether a canceled Wait or the session settles the batch.
	state      atomic.Int32
	cancelWait context.CancelFunc
	// withdrawn is closed once a canceled Wait withdraws the batch.
	withdrawnOnce sync.Once
	withdrawn     chan struct{}
	withdrawErr   error
	op            opScope
}

func (f *submitFuture) withdrawnCh() chan struct{} {
	f.withdrawnOnce.Do(func() { f.withdrawn = make(chan struct{}) })
	return f.withdrawn
}

const (
	submitPending int32 = iota
	submitSettled
	submitWithdrawn
)

// Wait blocks until the batch is accepted and returns its ticket. If ctx ends
// first, the batch is withdrawn and never appended, and Wait returns an
// [AbortedError] wrapping ctx's error, unless the session already settled the
// batch.
func (f *submitFuture) Wait(ctx context.Context) (*Ticket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	withdrawn := f.withdrawnCh()
	select {
	case ticket := <-f.ticketCh:
		return ticket, nil
	case err := <-f.errCh:
		return nil, err
	case <-withdrawn:
		return nil, f.withdrawErr
	case <-ctx.Done():
	}
	// Spec A4c: a canceled submit accepts nothing.
	if f.state.CompareAndSwap(submitPending, submitWithdrawn) {
		f.withdrawErr = f.op.fail(newAbortedSubmitError(ctx.Err()), 0)
		close(withdrawn)
		if f.cancelWait != nil {
			f.cancelWait()
		}
		return nil, f.withdrawErr
	}
	select {
	case ticket := <-f.ticketCh:
		return ticket, nil
	case err := <-f.errCh:
		return nil, err
	case <-withdrawn:
		return nil, f.withdrawErr
	}
}

// Ticket is an accepted batch's handle. Its Ack method waits for the batch's
// outcome.
type Ticket struct {
	ackCh   <-chan *inflightResult
	outcome ticketOutcome[inflightResult]
	op      opScope
}

// Ack waits until the batch is durable and returns its [AppendAck], or the
// error that ended it. Every call returns the same outcome. Canceling ctx
// stops only this wait.
func (t *Ticket) Ack(ctx context.Context) (*AppendAck, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	outcome, err := t.outcome.await(ctx, t.ackCh)
	if err != nil {
		return nil, t.op.fail(err, 0)
	}
	if outcome == nil {
		return nil, t.op.fail(makeProtocolError(errors.New("batch submit ticket resolved without a payload"), "ticket"), 0)
	}
	return outcome.ack, outcome.err
}

// ticketOutcome keeps a ticket's outcome once received, so every await returns
// it (spec A6). The sender sends one value and then closes the channel.
type ticketOutcome[T any] struct {
	once    sync.Once
	settled chan struct{}
	value   *T
}

func (o *ticketOutcome[T]) await(ctx context.Context, ch <-chan *T) (*T, error) {
	o.once.Do(func() { o.settled = make(chan struct{}) })
	// Prefer an already-settled outcome over a canceled context so once Flush
	// or a prior await observes settlement, Ack returns the outcome (spec A6, A7).
	select {
	case <-o.settled:
		return o.value, nil
	default:
	}
	select {
	case value, ok := <-ch:
		if ok {
			o.value = value
			close(o.settled)
			return o.value, nil
		}
		// Another await received the value and is closing o.settled.
		<-o.settled
		return o.value, nil
	default:
	}
	select {
	case <-o.settled:
		return o.value, nil
	case value, ok := <-ch:
		if ok {
			o.value = value
			close(o.settled)
			return o.value, nil
		}
		<-o.settled
		return o.value, nil
	case <-ctx.Done():
		return nil, newAbortedError(ctx.Err())
	}
}

var newFenceCommandRecordOp = opScope{operation: "new_fence_command_record", readOnly: true}

// NewFenceCommandRecord creates a fence command record for token, or clears
// the fencing token when token is empty. It fails with a [ValidationError] if
// token exceeds [MaxFencingTokenLength] bytes.
func NewFenceCommandRecord(token string, timestamp *uint64) (AppendRecord, error) {
	if len(token) > MaxFencingTokenLength {
		return AppendRecord{}, newFenceCommandRecordOp.fail(
			newValidationError(fmt.Sprintf("fencing token exceeds %d bytes in length", MaxFencingTokenLength)),
			0,
		)
	}
	record := AppendRecord{
		Headers: []Header{{Name: nil, Value: []byte("fence")}},
		Body:    []byte(token),
	}
	if timestamp != nil {
		ts := *timestamp
		record.Timestamp = &ts
	}
	return record, nil
}

// Create a new Trim command record.
func NewTrimCommandRecord(seqNum uint64, timestamp *uint64) AppendRecord {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, seqNum)
	record := AppendRecord{
		Headers: []Header{{Name: nil, Value: []byte("trim")}},
		Body:    buf,
	}
	if timestamp != nil {
		ts := *timestamp
		record.Timestamp = &ts
	}
	return record
}

// MeteredBytes returns the metered size of the record in bytes.
func (r AppendRecord) MeteredBytes() uint64 {
	return meteredRecordBytes(r.Headers, r.Body)
}

// MeteredBytes returns the metered size of the record in bytes.
func (r SequencedRecord) MeteredBytes() uint64 {
	return meteredRecordBytes(r.Headers, r.Body)
}

// MeteredBytes returns the total metered size of the batch's records in
// bytes.
func (i AppendInput) MeteredBytes() uint64 {
	var total uint64
	for _, record := range i.Records {
		total += record.MeteredBytes()
	}
	return total
}

func meteredRecordBytes(headers []Header, body []byte) uint64 {
	size := MinRecordMeteredBytes + 2*len(headers) + len(body)
	for _, header := range headers {
		size += len(header.Name) + len(header.Value)
	}
	return uint64(size)
}

func applyAppendSessionDefaults(opts *AppendSessionOptions) (*AppendSessionOptions, error) {
	if opts == nil {
		opts = &AppendSessionOptions{}
	} else {
		clone := *opts
		opts = &clone
	}

	if opts.MaxUnackedBytes == nil {
		opts.MaxUnackedBytes = new(uint64(defaultMaxInflightBytes))
	} else if *opts.MaxUnackedBytes < minInflightBytes {
		return nil, newValidationError(fmt.Sprintf("MaxUnackedBytes must be at least %d, got %d", minInflightBytes, *opts.MaxUnackedBytes))
	} else {
		opts.MaxUnackedBytes = new(*opts.MaxUnackedBytes)
	}

	return opts, nil
}
