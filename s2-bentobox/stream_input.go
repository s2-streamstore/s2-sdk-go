package bentobox

import (
	"context"
	"errors"
	"fmt"
	"sync"

	s2 "github.com/s2-streamstore/s2-sdk-go/s2"
	"github.com/tidwall/btree"
)

var errCannotAckBatch = errors.New("cannot acknowledge batch")

type batchAckStatus struct {
	Acked       bool
	FirstSeqNum uint64
	LastSeqNum  uint64
}

type toAckMap struct {
	stream string
	logger Logger
	// Cache generation captured when the session started, passed back on acks
	// so the cache can drop ones that predate a 416 tail reset.
	gen uint64

	mu    sync.Mutex
	inner *btree.Map[uint64, batchAckStatus]
	cache *seqNumCache
}

func newToAckMap(stream string, cache *seqNumCache, gen uint64, logger Logger) *toAckMap {
	return &toAckMap{
		stream: stream,
		logger: logger,
		gen:    gen,
		inner:  btree.NewMap[uint64, batchAckStatus](2),
		cache:  cache,
	}
}

func (tam *toAckMap) Add(records []s2.SequencedRecord) {
	if len(records) == 0 {
		return
	}

	tam.mu.Lock()
	defer tam.mu.Unlock()

	firstSeqNum := records[0].SeqNum
	lastSeqNum := records[len(records)-1].SeqNum

	tam.inner.Set(firstSeqNum, batchAckStatus{
		FirstSeqNum: firstSeqNum,
		LastSeqNum:  lastSeqNum,
		Acked:       false,
	})
}

func (tam *toAckMap) Len() int {
	tam.mu.Lock()
	defer tam.mu.Unlock()
	return tam.inner.Len()
}

func (tam *toAckMap) MarkDone(ctx context.Context, records []s2.SequencedRecord, updateCache bool) error {
	if len(records) == 0 {
		return nil
	}

	tam.mu.Lock()
	defer tam.mu.Unlock()

	seqNum := records[0].SeqNum

	batchStatus, ok := tam.inner.Get(seqNum)
	if !ok {
		return errCannotAckBatch
	}

	batchStatus.Acked = true
	tam.inner.Set(seqNum, batchStatus)

	// Walk the contiguous prefix of acked batches without mutating the map: if
	// the cache update fails we leave tracking untouched so the user can retry
	// (or so a subsequent contiguous ack can sweep the range up).
	var (
		toDelete  []uint64
		lastAcked *batchAckStatus
	)
	tam.inner.Scan(func(k uint64, v batchAckStatus) bool {
		if !v.Acked {
			return false
		}
		if lastAcked != nil && v.FirstSeqNum != lastAcked.LastSeqNum+1 {
			return false
		}
		toDelete = append(toDelete, k)
		cur := v
		lastAcked = &cur
		return true
	})

	if lastAcked != nil && updateCache {
		nextSeqNum := lastAcked.LastSeqNum + 1
		tam.logger.With("stream", tam.stream, "start_seq_num", nextSeqNum).Debug("Updating cached sequence number")
		if err := tam.cache.Set(ctx, tam.stream, nextSeqNum, tam.gen); err != nil {
			return err
		}
	}

	for _, k := range toDelete {
		tam.inner.Delete(k)
	}
	return nil
}

// Satisfied by *s2.ReadSession.
type readSession interface {
	Next() bool
	Record() s2.SequencedRecord
	Err() error
	Close() error
}

type streamInput struct {
	Stream       string
	session      readSession
	cache        *seqNumCache
	toAck        *toAckMap
	Logger       Logger
	closeSession func()
	closedCh     chan struct{}
	closeOnce    sync.Once

	// Fed by pump so ReadBatch can wait on records and nacks together.
	records     chan s2.SequencedRecord
	sessionDone chan struct{}
	sessionErr  error

	// Nacked batches waiting to be read again, oldest first. A nack never
	// waits for the reader: the reader may be waiting for the consumer to take
	// the next batch, and the consumer may be the one nacking.
	nackMu sync.Mutex
	nacked [][]s2.SequencedRecord
	// Has a value whenever nacked is non-empty. It can also have a leftover
	// value when nacked is empty, so ReadBatch checks again.
	nackReady chan struct{}
}

func newStreamInput(
	stream string,
	session readSession,
	closeSession func(),
	cache *seqNumCache,
	gen uint64,
	logger Logger,
) *streamInput {
	si := &streamInput{
		Stream:       stream,
		session:      session,
		cache:        cache,
		toAck:        newToAckMap(stream, cache, gen, logger),
		nackReady:    make(chan struct{}, 1),
		Logger:       logger,
		closeSession: closeSession,
		closedCh:     make(chan struct{}),
		records:      make(chan s2.SequencedRecord),
		sessionDone:  make(chan struct{}),
	}
	go si.pump()
	return si
}

func (si *streamInput) pump() {
	defer close(si.sessionDone)
	for si.session.Next() {
		select {
		case si.records <- si.session.Record():
		case <-si.closedCh:
			return
		}
	}
	si.sessionErr = si.session.Err()
}

func connectStreamInput(
	ctx context.Context,
	basin *s2.BasinClient,
	cache *seqNumCache,
	logger Logger,
	stream string,
	inputStartSeqNum InputStartSeqNum,
) (*streamInput, error) {
	streamClient := basin.Stream(s2.StreamName(stream))

	var opts s2.ReadOptions

	// Try getting the sequence number from cache. seqNumCache.Get only returns
	// ErrNoCacheEntry (no entry, or inner error logged as warning); it never
	// surfaces raw user cache errors here.
	startSeqNum, err := cache.Get(ctx, stream)
	// After Get, so a 416 racing in only raises the generation we capture and
	// this session's own acks are never dropped as stale.
	gen := cache.sessionGeneration(stream)
	if errors.Is(err, ErrNoCacheEntry) {
		// No cache entry: use the configured default start position.
		if inputStartSeqNum == InputStartSeqNumLatest {
			opts.Start = s2.ReadFromTailOffset(0)
		} else {
			opts.Start = s2.ReadFromSeqNum(0)
		}
	} else {
		opts.Start = s2.ReadFromSeqNum(startSeqNum)
	}

	startPos := "latest"
	if seqNum, ok := opts.Start.SeqNum(); ok {
		startPos = fmt.Sprintf("%d", seqNum)
	}
	logger.With("stream", stream, "start_pos", startPos).Debug("Starting to read")

	streamCtx, closeSession := context.WithCancel(ctx)

	session, err := streamClient.ReadSession(streamCtx, &opts)
	if err != nil {
		closeSession()
		return nil, err
	}

	return newStreamInput(stream, session, closeSession, cache, gen, logger), nil
}

func (si *streamInput) ReadBatch(ctx context.Context) ([]s2.SequencedRecord, AckFunc, error) {
	// Check for nacks first
	if records, ok := si.popNacked(); ok {
		return si.handleBatch(ctx, records)
	}

	// Check context
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-si.closedCh:
		return nil, nil, ErrInputClosed
	default:
	}

	// Wait on nacks too: an idle session may not yield a record for a long
	// time, and a nacked batch must not wait for one.
	for {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-si.closedCh:
			return nil, nil, ErrInputClosed
		case <-si.nackReady:
			// The nack check at the top of ReadBatch may already have taken
			// the batch this value was for.
			if records, ok := si.popNacked(); ok {
				return si.handleBatch(ctx, records)
			}
		case record := <-si.records:
			return si.handleBatch(ctx, []s2.SequencedRecord{record})
		case <-si.sessionDone:
			// Only Close closes the session, so a SessionClosedError means this input closed.
			var closed *s2.SessionClosedError
			if si.sessionErr != nil && !errors.As(si.sessionErr, &closed) {
				return nil, nil, si.sessionErr
			}
			return nil, nil, ErrInputClosed
		}
	}
}

func (si *streamInput) popNacked() ([]s2.SequencedRecord, bool) {
	si.nackMu.Lock()
	defer si.nackMu.Unlock()
	if len(si.nacked) == 0 {
		return nil, false
	}
	records := si.nacked[0]
	si.nacked[0] = nil
	si.nacked = si.nacked[1:]
	if len(si.nacked) > 0 {
		si.signalNacked()
	}
	return records, true
}

func (si *streamInput) signalNacked() {
	select {
	case si.nackReady <- struct{}{}:
	default:
	}
}

func (si *streamInput) handleBatch(_ context.Context, records []s2.SequencedRecord) ([]s2.SequencedRecord, AckFunc, error) {
	if len(records) == 0 {
		return records, func(context.Context, error) error { return nil }, nil
	}

	si.toAck.Add(records)

	// Guard against multiple invocations: ack/nack side effects (cache writes,
	// redelivery enqueues) must happen at most once per batch. A second call
	// returns the cached result of the first instead of double-acking or
	// re-enqueuing for redelivery, which would reprocess records.
	//
	// Bento calls the AckFunc "at least once" with no exactly-once guarantee,
	// so the implementation must be idempotent. Mirrors the sync.Once used by
	// Close.
	var (
		ackOnce   sync.Once
		ackResult error
	)
	ackFunc := func(c context.Context, e error) error {
		ackOnce.Do(func() {
			if e == nil {
				ackResult = si.ack(c, records)
			} else {
				ackResult = si.nack(c, records)
			}
		})
		return ackResult
	}

	return records, ackFunc, nil
}

func (si *streamInput) nack(_ context.Context, records []s2.SequencedRecord) error {
	si.Logger.With("stream", si.Stream).Debug("Nacking batch")

	si.nackMu.Lock()
	defer si.nackMu.Unlock()
	si.nacked = append(si.nacked, records)
	si.signalNacked()
	return nil
}

func (si *streamInput) ack(ctx context.Context, records []s2.SequencedRecord) error {
	withLog := []any{"stream", si.Stream}
	if len(records) > 0 {
		firstSeqNum := records[0].SeqNum
		lastSeqNum := records[len(records)-1].SeqNum
		withLog = append(withLog, "range", fmt.Sprintf("%d..=%d", firstSeqNum, lastSeqNum))
	}

	si.Logger.With(withLog...).Debug("Acknowledging batch")

	// Always persist acknowledged progress, even after the input is closed.
	// Acks are dispatched to Bento asynchronously and routinely complete after
	// the producing streamInput has been closed (session restart, stream
	// removal, shutdown). Skipping the cache write on close silently loses that
	// progress, so a reconnect or re-add resumes from a stale position and
	// re-delivers already-acked records.
	return si.toAck.MarkDone(ctx, records, true)
}

func (si *streamInput) Close(ctx context.Context) error {
	si.closeOnce.Do(func() {
		close(si.closedCh)
		si.closeSession()
		si.session.Close()
	})

	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
