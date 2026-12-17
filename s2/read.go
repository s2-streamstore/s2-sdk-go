package s2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
)

// tailWatchdogTimeout bounds how long a read session waits for the next
// message on a response (spec T7d).
// It's a variable so tests can shorten it.
var tailWatchdogTimeout = 20 * time.Second

// ReadStart is where a read starts: a sequence number, a timestamp, or a
// number of records before the tail. The zero value sets no start, so the
// read starts at the tail.
type ReadStart struct {
	kind  readStartKind
	value uint64
}

type readStartKind uint8

const (
	readStartTail readStartKind = iota
	readStartSeqNum
	readStartTimestamp
	readStartTailOffset
)

// ReadFromSeqNum starts a read at a sequence number.
func ReadFromSeqNum(seqNum uint64) ReadStart {
	return ReadStart{kind: readStartSeqNum, value: seqNum}
}

// ReadFromTimestamp starts a read at a timestamp.
func ReadFromTimestamp(timestamp uint64) ReadStart {
	return ReadStart{kind: readStartTimestamp, value: timestamp}
}

// ReadFromTailOffset starts a read a number of records before the tail.
func ReadFromTailOffset(offset uint64) ReadStart {
	return ReadStart{kind: readStartTailOffset, value: offset}
}

// SeqNum returns the sequence number the read starts at, if it starts at one.
func (s ReadStart) SeqNum() (uint64, bool) {
	return s.value, s.kind == readStartSeqNum
}

// Timestamp returns the timestamp the read starts at, if it starts at one.
func (s ReadStart) Timestamp() (uint64, bool) {
	return s.value, s.kind == readStartTimestamp
}

// TailOffset returns the number of records before the tail the read starts
// at, if it starts at one.
func (s ReadStart) TailOffset() (uint64, bool) {
	return s.value, s.kind == readStartTailOffset
}

// Options for [StreamClient.Read], [StreamClient.ReadSession] and
// [StreamClient.ReadBatchSession].
type ReadOptions struct {
	// Where to start. Defaults to the tail.
	Start ReadStart `json:"-"`
	// Most records to read. Must be at least 1 if set. A single Read returns
	// at most 1000.
	Count *uint64 `json:"count,omitempty"`
	// Most metered bytes to read. Must be at least 1 if set. A single Read
	// returns at most 1 MiB.
	Bytes *uint64 `json:"bytes,omitempty"`
	// Seconds to wait for new records at the tail. For Read, it defaults to 0
	// and is capped at 60. For a read session, it is the longest wait between
	// records, and defaults to no limit, or to 0 when Count, Bytes or Until is
	// set.
	Wait *uint32 `json:"wait,omitempty"`
	// Read only records with a timestamp before this.
	Until *uint64 `json:"until,omitempty"`
	// Start at the tail if Start is past it. Otherwise such a read fails
	// with a [*ReadUnwrittenError].
	Clamp *bool `json:"clamp,omitempty"`
	// How the read retries failures. Defaults to [ReadRetryPolicyBudgeted].
	RetryPolicy ReadRetryPolicy `json:"-"`
}

// ReadRetryPolicy controls retries for [StreamClient.Read],
// [StreamClient.ReadSession], and [StreamClient.ReadBatchSession].
type ReadRetryPolicy string

const (
	// Stop after RetryConfig.MaxAttempts consecutive failures (the default).
	// Each batch or heartbeat resets the retry budget for a read session.
	ReadRetryPolicyBudgeted ReadRetryPolicy = "budgeted"

	// Ignore RetryConfig.MaxAttempts and retry transient failures indefinitely.
	// Backoff still uses the stream handle's MinBaseDelay and MaxBaseDelay
	// and honors the server's retry-after-ms header.
	//
	// A non-retryable error or [Client.Close] stops retries immediately.
	// Canceling the context passed to Read cancels that call. To stop a read
	// session, close it or cancel the context used to open it.
	//
	// The SDK logs retries only at debug level. To detect outages or record
	// retry metrics, set RetryConfig.OnRetry on the client or on a stream
	// handle via [StreamClient.WithRetryConfig].
	ReadRetryPolicyUnbounded ReadRetryPolicy = "unbounded"
)

func buildReadQueryParams(opts *ReadOptions) string {
	if opts == nil {
		return ""
	}
	params := url.Values{}
	switch opts.Start.kind {
	case readStartSeqNum:
		params.Set("seq_num", strconv.FormatUint(opts.Start.value, 10))
	case readStartTimestamp:
		params.Set("timestamp", strconv.FormatUint(opts.Start.value, 10))
	case readStartTailOffset:
		params.Set("tail_offset", strconv.FormatUint(opts.Start.value, 10))
	}
	if opts.Count != nil {
		params.Set("count", strconv.FormatUint(*opts.Count, 10))
	}
	if opts.Bytes != nil {
		params.Set("bytes", strconv.FormatUint(*opts.Bytes, 10))
	}
	if opts.Wait != nil {
		params.Set("wait", strconv.FormatUint(uint64(*opts.Wait), 10))
	}
	if opts.Until != nil {
		params.Set("until", strconv.FormatUint(*opts.Until, 10))
	}
	if opts.Clamp != nil {
		params.Set("clamp", strconv.FormatBool(*opts.Clamp))
	}
	return params.Encode()
}

// startSeqNum returns the sequence number opts start at, if any.
func (opts *ReadOptions) startSeqNum() (uint64, bool) {
	if opts == nil {
		return 0, false
	}
	return opts.Start.SeqNum()
}

func validateReadOptions(opts *ReadOptions) error {
	if opts == nil {
		return nil
	}
	// Retry policies are only sent by callers, so they are closed (spec F3).
	switch opts.RetryPolicy {
	case "", ReadRetryPolicyBudgeted, ReadRetryPolicyUnbounded:
	default:
		return newValidationError(fmt.Sprintf("unknown ReadRetryPolicy %q", opts.RetryPolicy))
	}
	// Spec R2.
	if opts.Count != nil && *opts.Count == 0 {
		return newValidationError("read count must be at least 1")
	}
	if opts.Bytes != nil && *opts.Bytes == 0 {
		return newValidationError("read bytes must be at least 1")
	}
	return nil
}

// Read reads one batch of records, without opening a session. The batch may
// be empty, such as when the read reaches the tail and no new record arrives
// before the wait ends. By default the server answers at once. With opts.Wait
// set, the server waits up to that many seconds for new records at the tail,
// and the request timeout is extended by opts.Wait. The server caps the wait
// at 60 seconds. opts.Count and opts.Bytes limit the batch. Even without them,
// a batch holds at most 1000 records and 1 MiB. To keep reading as new
// records arrive, use [StreamClient.ReadSession].
//
// Retryable failures are retried with the stream handle's retry
// configuration, up to its RetryConfig.MaxAttempts unless opts.RetryPolicy
// is [ReadRetryPolicyUnbounded].
func (s *StreamClient) Read(ctx context.Context, opts *ReadOptions) (*ReadBatch, error) {
	op := streamOp("read", BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadOptions(opts); err != nil {
		return nil, op.fail(err, 0)
	}

	queryParams := buildReadQueryParams(opts)
	path := fmt.Sprintf("/streams/%s/records", url.PathEscape(string(s.name)))
	if len(queryParams) > 0 {
		path += "?" + queryParams
	}

	// A long poll may hold the response for up to wait, so the request
	// timeout is extended by wait (spec T7b).
	client := s.basinClient.httpClient
	requestTimeout := s.basinClient.requestTimeout
	if opts != nil && opts.Wait != nil && *opts.Wait > 0 {
		wait := time.Duration(*opts.Wait) * time.Second
		if requestTimeout > 0 {
			requestTimeout = saturatingAddDuration(requestTimeout, wait)
		}
		if client.Timeout > 0 {
			extended := *client
			extended.Timeout = saturatingAddDuration(extended.Timeout, wait)
			client = &extended
		}
	}

	unbounded := opts != nil && opts.RetryPolicy == ReadRetryPolicyUnbounded
	batch, err := withReadRetries(ctx, op, s.retry(), s.logger, unbounded, func(ctx context.Context) (*ReadBatch, error) {
		httpClient := &httpClient{
			client:            client,
			requestTimeout:    requestTimeout,
			connectionTimeout: s.basinClient.connectionTimeout,
			baseURL:           s.basinClient.baseURL,
			accessToken:       s.basinClient.accessToken.reveal(),
			logger:            s.logger,
			basinName:         s.basinClient.basinHeaderValue(),
			compression:       s.basinClient.compression,
		}

		var pbBatch pb.ReadBatch
		if err := httpClient.requestProto(
			ctx,
			"GET",
			path,
			nil,
			&pbBatch,
			s.encryptionKey,
			s.streamConfig,
		); err != nil {
			return nil, err
		}

		return convertPbReadBatch(&pbBatch), nil
	})

	if err != nil {
		return nil, err
	}

	return batch, nil
}

func (r *streamReader) buildAttemptOptions(plannedDelay time.Duration) *ReadOptions {
	r.stateMu.RLock()
	hasNextSeq := r.hasNextSeq
	nextSeq := r.nextSeq
	recordsRead := r.recordsRead
	bytesRead := r.bytesRead
	lastTailAt := r.lastTailAt
	r.stateMu.RUnlock()

	var opts *ReadOptions
	if r.baseOpts != nil {
		opts = cloneReadSessionOptions(r.baseOpts)
	} else if hasNextSeq {
		opts = &ReadOptions{}
	} else {
		return nil
	}

	if hasNextSeq {
		opts.Start = ReadFromSeqNum(nextSeq)
		opts.Clamp = nil
	}

	if r.baseOpts != nil {
		if r.baseOpts.Count != nil {
			baseCount := *r.baseOpts.Count
			var remaining uint64
			if recordsRead >= baseCount {
				remaining = 0
			} else {
				remaining = baseCount - recordsRead
			}
			opts.Count = &remaining
		}
		if r.baseOpts.Bytes != nil {
			baseBytes := *r.baseOpts.Bytes
			var remaining uint64
			if bytesRead >= baseBytes {
				remaining = 0
			} else {
				remaining = baseBytes - bytesRead
			}
			opts.Bytes = &remaining
		}
		// A resumed request sends the wait left on the wait clock. The
		// clock starts at the first record or heartbeat, and restarts on
		// every record and when a reduced-wait request ends with wait left.
		if r.baseOpts.Wait != nil {
			waitSecs := *r.baseOpts.Wait
			if !lastTailAt.IsZero() {
				elapsedSecs := uint64(max(saturatingAddDuration(time.Since(lastTailAt), plannedDelay), 0) / time.Second)
				if elapsedSecs >= uint64(waitSecs) {
					waitSecs = 0
				} else {
					waitSecs -= uint32(elapsedSecs)
				}
			}
			opts.Wait = &waitSecs
		}
	}

	if opts.Count == nil && opts.Bytes == nil && opts.Wait == nil && opts.Start == (ReadStart{}) && opts.Until == nil && opts.Clamp == nil {
		return nil
	}
	return opts
}

// checkBatch rejects an invalid batch before it changes any session state
// (spec R6).
func (r *streamReader) checkBatch(batch *ReadBatch) error {
	r.stateMu.RLock()
	cursor := readCursor{seqNum: r.nextSeq, timestamp: r.nextTS, known: r.hasNextSeq}
	lastTail := r.lastTail
	r.stateMu.RUnlock()
	if err := validateReadBatch(batch, cursor, lastTail); err != nil {
		return makeProtocolError(err, "read session batch validation")
	}
	return nil
}

// readCursor is the position the next record must be at or past: the last
// record's seq_num + 1 and its timestamp, the latest heartbeat's tail, or an
// unclamped seq_num start with timestamp 0.
type readCursor struct {
	seqNum    uint64
	timestamp uint64
	known     bool
}

func validateReadBatch(batch *ReadBatch, cursor readCursor, lastTail *StreamPosition) error {
	tail := batch.Tail
	if len(batch.Records) == 0 && tail == nil {
		return errors.New("read batch was empty with no tail")
	}
	if tail != nil && lastTail != nil && (tail.SeqNum < lastTail.SeqNum || tail.Timestamp < lastTail.Timestamp) {
		return fmt.Errorf("read batch tail (%d, %d) regressed below last observed tail (%d, %d)",
			tail.SeqNum, tail.Timestamp, lastTail.SeqNum, lastTail.Timestamp)
	}

	if len(batch.Records) == 0 {
		if cursor.known && tail.SeqNum < cursor.seqNum {
			return fmt.Errorf("read heartbeat tail seq_num %d is below next_seq_num %d", tail.SeqNum, cursor.seqNum)
		}
		if cursor.known && tail.Timestamp < cursor.timestamp {
			return fmt.Errorf("read heartbeat tail timestamp %d is below cursor timestamp %d", tail.Timestamp, cursor.timestamp)
		}
		return nil
	}

	first := batch.Records[0]
	if cursor.known && first.SeqNum < cursor.seqNum {
		return fmt.Errorf("read batch contained seq_num %d below resolved cursor %d", first.SeqNum, cursor.seqNum)
	}
	if cursor.known && first.Timestamp < cursor.timestamp {
		return fmt.Errorf("read batch contained timestamp %d below cursor timestamp %d", first.Timestamp, cursor.timestamp)
	}
	for i := 1; i < len(batch.Records); i++ {
		prev, cur := batch.Records[i-1], batch.Records[i]
		if cur.SeqNum <= prev.SeqNum {
			return fmt.Errorf("read batch contained out-of-order or duplicate seq_num %d after %d", cur.SeqNum, prev.SeqNum)
		}
		if cur.Timestamp < prev.Timestamp {
			return fmt.Errorf("read batch contained decreasing timestamp %d after %d", cur.Timestamp, prev.Timestamp)
		}
	}

	last := batch.Records[len(batch.Records)-1]
	if last.SeqNum == math.MaxUint64 {
		return errors.New("read batch record seq_num MaxUint64 has no representable successor")
	}
	if tail != nil && (tail.SeqNum <= last.SeqNum || tail.Timestamp < last.Timestamp) {
		return fmt.Errorf("read batch tail (%d, %d) is not at or past last record (%d, %d)",
			tail.SeqNum, tail.Timestamp, last.SeqNum, last.Timestamp)
	}
	return nil
}

func (r *streamReader) advanceState(recordCount, meteredBytes uint64, last SequencedRecord) {
	r.stateMu.Lock()
	r.recordsRead += recordCount
	r.bytesRead += meteredBytes
	r.nextSeq = last.SeqNum + 1
	r.hasNextSeq = true
	r.nextTS = last.Timestamp
	r.lastTailAt = time.Now()
	r.stateMu.Unlock()
}

func (r *streamReader) shouldContinueAfterReducedWait(attemptOpts *ReadOptions, fetchedRecord bool) bool {
	if !fetchedRecord || r.baseOpts == nil || r.baseOpts.Wait == nil {
		return false
	}
	if attemptOpts == nil || attemptOpts.Wait == nil || *attemptOpts.Wait >= *r.baseOpts.Wait {
		return false
	}
	return !r.limitsReached()
}

func formatTerminalStatus(status *int) string {
	if status == nil {
		return "<missing>"
	}
	return strconv.Itoa(*status)
}

func hasReadStopOption(opts *ReadOptions) bool {
	return opts != nil && (opts.Count != nil || opts.Bytes != nil || opts.Until != nil || opts.Wait != nil)
}

func (r *streamReader) limitsReached() bool {
	if r.baseOpts == nil {
		return false
	}
	if r.baseOpts.Count != nil && r.recordsRead >= *r.baseOpts.Count {
		return true
	}
	if r.baseOpts.Bytes != nil && r.bytesRead >= *r.baseOpts.Bytes {
		return true
	}
	return false
}
