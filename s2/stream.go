package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"

	"google.golang.org/protobuf/proto"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// StreamClient is a handle for one stream in a basin. Get one from
// [BasinClient.Stream] or [BasinClient.StreamWithOptions], or derive one with
// [StreamClient.WithAccessToken], [StreamClient.WithStreamConfig],
// [StreamClient.WithEncryptionKey], or [StreamClient.WithRetryConfig].
type StreamClient struct {
	name          StreamName
	basinClient   *BasinClient
	logger        *slog.Logger
	encryptionKey *EncryptionKey
	streamConfig  *StreamConfig
	// Overrides the basin's retry configuration when set.
	retryConfig          *RetryConfig
	appendSessionFactory func(ctx context.Context) (*transportAppendSession, error)
	// Set when the basin or stream name is invalid; calls fail with it
	// before sending.
	invalidErr error
}

// Stream returns a handle for the named stream. If the name is invalid, calls
// through the handle fail with a [ValidationError].
func (b *BasinClient) Stream(name StreamName) *StreamClient {
	s := &StreamClient{
		name:        name,
		basinClient: b,
		logger:      b.logger,
		invalidErr:  b.invalidNameErr,
	}
	if s.invalidErr == nil {
		s.invalidErr = validateStreamName(name)
	}
	return s
}

// Options for creating a [StreamClient].
type StreamOptions struct {
	// Client-supplied encryption key material for append and read operations.
	EncryptionKey *EncryptionKey
	// Stream configuration to apply if the stream is created on append, read,
	// or check-tail. Sent on every append, read and check-tail, including
	// each request of a session. Unset fields inherit the basin's default stream configuration.
	// Ignored if the stream already exists.
	StreamConfig *StreamConfig
	// Retry configuration for calls and sessions on this stream handle.
	// Fields left unset keep the basin handle's values.
	RetryConfig *RetryConfig
}

// StreamWithOptions returns a handle for the named stream with the given
// options. It fails with a [ValidationError] if the basin name, stream name,
// or an option is invalid.
func (b *BasinClient) StreamWithOptions(name StreamName, opts *StreamOptions) (*StreamClient, error) {
	op := streamOp("stream", BasinName(b.name), name, true)
	if b.invalidNameErr != nil {
		return nil, op.fail(b.invalidNameErr, 0)
	}
	if err := validateStreamName(name); err != nil {
		return nil, op.fail(err, 0)
	}
	s := b.Stream(name)
	if opts == nil {
		return s, nil
	}
	clonedKey := cloneEncryptionKeyPtr(opts.EncryptionKey)
	if err := validateStreamEncryptionKey(clonedKey); err != nil {
		return nil, op.fail(err, 0)
	}
	s.encryptionKey = clonedKey

	clonedConfig := cloneStreamConfigPtr(opts.StreamConfig)
	if err := validateStreamConfig(clonedConfig); err != nil {
		return nil, op.fail(err, 0)
	}
	s.streamConfig = clonedConfig

	derived, err := s.withRetryConfig(opts.RetryConfig)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return derived, nil
}

// WithStreamConfig returns a stream handle configured with a create-on-first-use
// [StreamConfig] sent on every append, read, check-tail, and session opened from
// it. Unset fields inherit the basin's default stream configuration, and the
// server ignores the configuration if the stream already exists.
//
// Pass nil to clear the stream configuration so no configuration is sent. Other
// settings keep this handle's values; this handle and sessions already opened
// are unaffected. It fails with a [ValidationError] if config is invalid, such
// as containing an invalid or unrecognized [RetentionPolicy].
func (s *StreamClient) WithStreamConfig(config *StreamConfig) (*StreamClient, error) {
	cloned := cloneStreamConfigPtr(config)
	if err := validateStreamConfig(cloned); err != nil {
		return nil, streamOp("with_stream_config", BasinName(s.basinClient.name), s.name, true).fail(err, 0)
	}
	derived := *s
	derived.streamConfig = cloned
	return &derived, nil
}

// WithEncryptionKey returns a stream handle configured with an [EncryptionKey]
// for append, read, and session calls opened from it. [StreamClient.CheckTail]
// never sends an encryption key.
//
// Pass nil to clear the encryption key so no key is sent. Other settings keep
// this handle's values; this handle and sessions already opened are unaffected.
// It fails with a [ValidationError] if key is a non-nil zero [EncryptionKey].
func (s *StreamClient) WithEncryptionKey(key *EncryptionKey) (*StreamClient, error) {
	cloned := cloneEncryptionKeyPtr(key)
	if err := validateStreamEncryptionKey(cloned); err != nil {
		return nil, streamOp("with_encryption_key", BasinName(s.basinClient.name), s.name, true).fail(err, 0)
	}
	derived := *s
	derived.encryptionKey = cloned
	return &derived, nil
}

// WithRetryConfig returns a stream handle that retries with config. Settings
// left unset in config keep this handle's values. Sessions already opened keep
// their retry settings. It fails with a [ValidationError] if the resulting
// settings are invalid.
func (s *StreamClient) WithRetryConfig(config *RetryConfig) (*StreamClient, error) {
	derived, err := s.withRetryConfig(config)
	if err != nil {
		return nil, streamOp("with_retry_config", BasinName(s.basinClient.name), s.name, true).fail(err, 0)
	}
	return derived, nil
}

// WithAccessToken returns a stream handle that authenticates with accessToken.
// The returned handle shares the parent client's connections and [Client.Close]
// lifecycle and keeps this handle's other settings, including any encryption
// key, stream config, and retry configuration. This handle and sessions
// already opened keep their access token. WithAccessToken fails with a
// [ValidationError] if accessToken is empty or not a valid HTTP header value.
func (s *StreamClient) WithAccessToken(accessToken string) (*StreamClient, error) {
	if err := validateAccessToken(accessToken); err != nil {
		return nil, streamOp("with_access_token", BasinName(s.basinClient.name), s.name, true).fail(err, 0)
	}
	derived := *s
	derived.basinClient = s.basinClient.withAccessToken(accessToken)
	return &derived, nil
}

// withRetryConfig returns a copy of the handle whose retry configuration is
// its own with each field that override sets replaced.
func (s *StreamClient) withRetryConfig(override *RetryConfig) (*StreamClient, error) {
	if override == nil {
		return s, nil
	}
	resolved, err := resolveRetryConfig(s.retry(), override)
	if err != nil {
		return nil, err
	}
	derived := *s
	derived.retryConfig = resolved
	return &derived, nil
}

// retry returns the retry configuration for calls on the handle.
func (s *StreamClient) retry() *RetryConfig {
	switch {
	case s.retryConfig != nil:
		return s.retryConfig
	case s.basinClient.retryConfig != nil:
		return s.basinClient.retryConfig
	default:
		return defaultRetryConfig
	}
}

// Name returns the stream's name.
func (s *StreamClient) Name() StreamName {
	return s.name
}

const s2StreamConfigHeader = "s2-stream-config"

// encodeStreamConfigHeader encodes config as compact visible-ASCII JSON for
// the s2-stream-config header, escaping characters outside 0x20-0x7E as
// \uXXXX (using UTF-16 surrogate pairs above U+FFFF) so the server accepts
// the header value (spec C4).
func encodeStreamConfigHeader(config *StreamConfig) (string, error) {
	if config == nil {
		return "", nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(config); err != nil {
		var validationErr *ValidationError
		if errors.As(err, &validationErr) {
			return "", validationErr
		}
		return "", newValidationError(fmt.Sprintf("cannot marshal stream config: %v", err))
	}
	encoded := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	return escapeNonVisibleASCII(encoded), nil
}

func escapeNonVisibleASCII(data []byte) string {
	allVisibleASCII := true
	for _, b := range data {
		if b < 0x20 || b > 0x7e {
			allVisibleASCII = false
			break
		}
	}
	if allVisibleASCII {
		return string(data)
	}

	var b strings.Builder
	b.Grow(len(data))
	for _, r := range string(data) {
		if r >= 0x20 && r <= 0x7e {
			b.WriteByte(byte(r))
			continue
		}
		if r <= 0xffff {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		r1, r2 := utf16.EncodeRune(r)
		fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
	}
	return b.String()
}

func setStreamConfigHeader(headers http.Header, config *StreamConfig) error {
	if config == nil {
		return nil
	}

	encoded, err := encodeStreamConfigHeader(config)
	if err != nil {
		return err
	}

	headers.Set(s2StreamConfigHeader, encoded)
	return nil
}

func validateStreamEncryptionKey(key *EncryptionKey) error {
	if key != nil && key.isZero() {
		return newValidationError("stream encryption key cannot be empty; use s2.NewEncryptionKey or s2.NewEncryptionKeyFromBytes")
	}
	return nil
}

// validateStreamConfig fails if config cannot be sent, so the stream handle
// fails when built rather than on its first request (spec C4).
func validateStreamConfig(config *StreamConfig) error {
	if config == nil {
		return nil
	}
	_, err := encodeStreamConfigHeader(config)
	return err
}

func (s *StreamClient) getHTTPClient() *http.Client {
	return s.basinClient.client.streamingClient
}

// CheckTail returns the tail of the stream: the sequence number the next
// record will get, and the timestamp of the last record.
func (s *StreamClient) CheckTail(ctx context.Context) (StreamPosition, error) {
	op := streamOp("check_tail", BasinName(s.basinClient.name), s.name, true).on(s.basinClient.client)
	if err := s.invalidErr; err != nil {
		return StreamPosition{}, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	path := fmt.Sprintf("/streams/%s/records/tail", url.PathEscape(string(s.name)))
	// The stream config applies if the call creates the stream (spec C4).
	var headers map[string]string
	if s.streamConfig != nil {
		encoded, err := encodeStreamConfigHeader(s.streamConfig)
		if err != nil {
			return StreamPosition{}, op.fail(err, 0)
		}
		headers = map[string]string{s2StreamConfigHeader: encoded}
	}

	return withRetries(ctx, op, s.retry(), s.logger, func(ctx context.Context) (StreamPosition, error) {
		httpClient := &httpClient{
			client:            s.basinClient.httpClient,
			requestTimeout:    s.basinClient.requestTimeout,
			connectionTimeout: s.basinClient.connectionTimeout,
			baseURL:           s.basinClient.baseURL,
			accessToken:       s.basinClient.accessToken.reveal(),
			logger:            s.logger,
			basinName:         s.basinClient.basinHeaderValue(),
			compression:       s.basinClient.compression,
		}

		var raw map[string]json.RawMessage
		if err := httpClient.requestWithHeaders(ctx, "GET", path, nil, &raw, headers); err != nil {
			return StreamPosition{}, err
		}
		tail, ok := decodeTailObject(raw["tail"])
		if !ok {
			return StreamPosition{}, makeProtocolError(errors.New("tail response missing required tail position"), "check_tail response decode")
		}

		return tail, nil
	})
}

// parseHTTPError decodes a non-2xx response under the client's compression
// setting.
func parseHTTPError(resp *http.Response, compression CompressionType) error {
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
	if readErr != nil {
		return withRetryAfter(newBodyReadError(resp.StatusCode), resp.Header)
	}
	// A body too large to read whole is unreadable, so the message is the
	// status, never part of the body (spec E2).
	if len(body) > maxErrorBodyBytes {
		return withRetryAfter(decodeAPIError(resp.StatusCode, nil), resp.Header)
	}
	// A body in an encoding the request didn't advertise is unreadable
	// (spec C6, E2).
	comp, _, ok := responseContentEncoding(resp.Header, compression)
	if !ok {
		return withRetryAfter(decodeAPIError(resp.StatusCode, nil), resp.Header)
	}
	if comp != internalframing.CompressionNone {
		decompressed, err := internalframing.DecompressBounded(body, comp, maxErrorBodyBytes)
		if err != nil {
			// A body that cannot be decompressed, or is too large once it
			// is, is treated as empty, so the call still fails with this
			// status (spec E2).
			return withRetryAfter(decodeAPIError(resp.StatusCode, nil), resp.Header)
		}
		body = decompressed
	}
	return withRetryAfter(decodeAPIError(resp.StatusCode, body), resp.Header)
}

// withRetryAfter records the response's retry-after-ms delay on err.
func withRetryAfter(err error, header http.Header) error {
	var s2Err *ServerError
	if !errors.As(err, &s2Err) {
		return err
	}
	if delay, ok := parseRetryAfter(header); ok {
		s2Err.retryAfter = delay
	}
	return err
}

// parseRetryAfter reads a single retry-after-ms header: ASCII digits after
// trimming spaces and tabs, saturating at 60 s. A repeated or malformed
// header is ignored (spec T3).
func parseRetryAfter(header http.Header) (time.Duration, bool) {
	values := header.Values(retryAfterMsHeader)
	if len(values) != 1 {
		return 0, false
	}
	digits := strings.Trim(values[0], " \t")
	if digits == "" {
		return 0, false
	}
	var ms uint64
	for i := range len(digits) {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if ms <= maxRetryAfterMs {
			ms = ms*10 + uint64(c-'0')
		}
	}
	return time.Duration(min(ms, maxRetryAfterMs)) * time.Millisecond, true
}

// responseContentEncoding parses a response's Content-Encoding, which must be
// identity or the configured compression (spec C6).
func responseContentEncoding(header http.Header, compression CompressionType) (internalframing.CompressionType, string, bool) {
	values := header.Values("Content-Encoding")
	if len(values) == 0 {
		return internalframing.CompressionNone, "", true
	}
	if len(values) > 1 {
		return internalframing.CompressionNone, strings.Join(values, ", "), false
	}
	comp, ok := internalframing.ParseContentEncoding(values[0])
	return comp, values[0], ok && compression.Accepts(comp)
}

// checkFrameCompression fails a session frame compressed with an algorithm
// the session didn't ask for (spec C6, T9).
func checkFrameCompression(frame *internalframing.S2SFrame, compression CompressionType, operation string) error {
	if compression.Accepts(frame.Compression) {
		return nil
	}
	got := frame.Compression.ContentEncoding()
	if got == "" {
		got = fmt.Sprintf("unknown compression %d", frame.Compression)
	}
	return makeProtocolError(fmt.Errorf("frame compressed with %s, but the session asked for %s", got, compression.AcceptEncoding()), operation)
}

// checkResponseEncoding fails a 2xx response in an encoding the request
// didn't ask for, even when the caller ignores its body (spec C6).
func checkResponseEncoding(header http.Header, compression CompressionType) error {
	if _, raw, ok := responseContentEncoding(header, compression); !ok {
		return makeProtocolError(fmt.Errorf("unexpected Content-Encoding %q", raw), "response body decompression")
	}
	return nil
}

// checkSessionResponseEncoding fails an s2s 200 OK response carrying a
// Content-Encoding other than identity; s2s compresses per frame instead of
// encoding the HTTP body (spec C6, T9, s2s.md).
func checkSessionResponseEncoding(header http.Header, operation string) error {
	if _, raw, ok := responseContentEncoding(header, CompressionNone); !ok {
		return makeProtocolError(fmt.Errorf("unexpected Content-Encoding %q", raw), operation)
	}
	return nil
}

func decompressResponseBody(resp *http.Response, data []byte, compression CompressionType) ([]byte, error) {
	if err := checkResponseEncoding(resp.Header, compression); err != nil {
		return nil, err
	}
	comp, _, _ := responseContentEncoding(resp.Header, compression)
	if comp == internalframing.CompressionNone {
		return data, nil
	}
	decompressed, err := internalframing.DecompressBounded(data, comp, maxUnaryResponseBytes)
	if err != nil {
		return nil, makeProtocolError(err, "response body decompression")
	}
	return decompressed, nil
}

func parseReadBatch(data []byte) (*ReadBatch, error) {
	var pbBatch pb.ReadBatch
	if err := proto.Unmarshal(data, &pbBatch); err != nil {
		return nil, makeProtocolError(err, "read batch decode")
	}
	return convertPbReadBatch(&pbBatch), nil
}

func convertPbReadBatch(pbBatch *pb.ReadBatch) *ReadBatch {
	records := make([]SequencedRecord, len(pbBatch.Records))
	for i, pbRecord := range pbBatch.Records {
		records[i] = convertPbSequencedRecord(pbRecord)
	}

	batch := &ReadBatch{
		Records: records,
	}

	if pbBatch.Tail != nil {
		batch.Tail = convertPbStreamPosition(pbBatch.Tail)
	}

	return batch
}

func convertPbSequencedRecord(pbRecord *pb.SequencedRecord) SequencedRecord {
	headers := make([]Header, len(pbRecord.Headers))
	for i, pbHeader := range pbRecord.Headers {
		headers[i] = Header{
			Name:  pbHeader.Name,
			Value: pbHeader.Value,
		}
	}

	return SequencedRecord{
		SeqNum:    pbRecord.SeqNum,
		Timestamp: pbRecord.Timestamp,
		Headers:   headers,
		Body:      pbRecord.Body,
	}
}

func convertPbStreamPosition(pbPos *pb.StreamPosition) *StreamPosition {
	if pbPos == nil {
		return nil
	}
	return &StreamPosition{
		SeqNum:    pbPos.SeqNum,
		Timestamp: pbPos.Timestamp,
	}
}

func isExpectedFrameReadError(err error) bool {
	if err == nil {
		return false
	}

	switch {
	case errors.Is(err, io.EOF),
		errors.Is(err, io.ErrClosedPipe),
		errors.Is(err, net.ErrClosed),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, http.ErrBodyReadAfterClose):
		return true
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return isExpectedFrameReadError(urlErr.Err)
	}

	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return isExpectedFrameReadError(netErr.Err)
	}

	return false
}

// decodeAppendAck converts an ack, failing with a ProtocolError if any of
// its positions is missing (spec A1).
func decodeAppendAck(pbAck *pb.AppendAck, context string) (*AppendAck, error) {
	switch {
	case pbAck.Start == nil:
		return nil, makeProtocolError(errors.New("ack has no start"), context)
	case pbAck.End == nil:
		return nil, makeProtocolError(errors.New("ack has no end"), context)
	case pbAck.Tail == nil:
		return nil, makeProtocolError(errors.New("ack has no tail"), context)
	}
	return &AppendAck{
		Start: StreamPosition{SeqNum: pbAck.Start.SeqNum, Timestamp: pbAck.Start.Timestamp},
		End:   StreamPosition{SeqNum: pbAck.End.SeqNum, Timestamp: pbAck.End.Timestamp},
		Tail:  StreamPosition{SeqNum: pbAck.Tail.SeqNum, Timestamp: pbAck.Tail.Timestamp},
	}, nil
}

// checkAppendAck checks an ack against the batch it settles (spec A1): the ack
// covers exactly count records, starts at matchSeqNum when set, has ordered
// timestamps, and has a tail at or after its end. On a session, prev is the
// previous ack, and the ack must not go back from it.
func checkAppendAck(ack *AppendAck, count int, matchSeqNum *uint64, prev *AppendAck) error {
	start, end, tail := ack.Start, ack.End, ack.Tail
	switch {
	case end.SeqNum < start.SeqNum || end.SeqNum-start.SeqNum != uint64(count):
		return fmt.Errorf("ack covers seq_nums from %d up to %d, but the batch has %d record(s)", start.SeqNum, end.SeqNum, count)
	case matchSeqNum != nil && start.SeqNum != *matchSeqNum:
		return fmt.Errorf("ack starts at seq_num %d, not the batch's match_seq_num %d", start.SeqNum, *matchSeqNum)
	case end.Timestamp < start.Timestamp:
		return fmt.Errorf("ack end timestamp %d is before its start timestamp %d", end.Timestamp, start.Timestamp)
	case count == 1 && end.Timestamp != start.Timestamp:
		return fmt.Errorf("ack for one record has start timestamp %d and end timestamp %d", start.Timestamp, end.Timestamp)
	case tail.SeqNum < end.SeqNum || tail.Timestamp < end.Timestamp:
		return fmt.Errorf("ack tail (%d, %d) is before its end (%d, %d)", tail.SeqNum, tail.Timestamp, end.SeqNum, end.Timestamp)
	case tail.SeqNum == end.SeqNum && tail.Timestamp != end.Timestamp:
		return fmt.Errorf("ack tail timestamp %d differs from end timestamp %d at the same seq_num", tail.Timestamp, end.Timestamp)
	}
	if prev == nil {
		return nil
	}
	switch {
	case start.SeqNum < prev.End.SeqNum || start.Timestamp < prev.End.Timestamp:
		return fmt.Errorf("ack start (%d, %d) is before the previous ack's end (%d, %d)",
			start.SeqNum, start.Timestamp, prev.End.SeqNum, prev.End.Timestamp)
	case tail.SeqNum < prev.Tail.SeqNum || tail.Timestamp < prev.Tail.Timestamp:
		return fmt.Errorf("ack tail (%d, %d) is before the previous ack's tail (%d, %d)",
			tail.SeqNum, tail.Timestamp, prev.Tail.SeqNum, prev.Tail.Timestamp)
	}
	return nil
}

const (
	// Minimum metered size in bytes of a record: one with no body or
	// headers.
	MinRecordMeteredBytes = 8
	// Maximum number of records allowed in a single append batch.
	MaxBatchRecords = 1000
	// Maximum metered size in bytes for a single append batch (1 MiB).
	// MaxBatchMeteredBytes is also the largest metered size a single record
	// can have, since a record must fit in a batch.
	MaxBatchMeteredBytes = 1 * 1024 * 1024 // 1 MiB
	// Maximum fencing token length in bytes.
	MaxFencingTokenLength = 36
)

func validateAppendInput(input *AppendInput) (int64, error) {
	if input == nil {
		return 0, newValidationError("append input must not be nil")
	}
	if len(input.Records) == 0 {
		return 0, newValidationError("append input must contain at least one record")
	}
	if len(input.Records) > MaxBatchRecords {
		return 0, newValidationError(fmt.Sprintf("cannot append more than %d records at once, got %d", MaxBatchRecords, len(input.Records)))
	}
	if input.FencingToken != nil && len(*input.FencingToken) > MaxFencingTokenLength {
		return 0, newValidationError(fmt.Sprintf("fencing token exceeds %d bytes in length", MaxFencingTokenLength))
	}
	for _, record := range input.Records {
		if isFenceCommand(record) && len(record.Body) > MaxFencingTokenLength {
			return 0, newValidationError(fmt.Sprintf("fence command token exceeds %d bytes in length", MaxFencingTokenLength))
		}
	}

	if input.MatchSeqNum != nil && uint64(len(input.Records)) > math.MaxUint64-*input.MatchSeqNum {
		return 0, newValidationError("match_seq_num plus the number of records exceeds the largest uint64")
	}

	size := input.MeteredBytes()
	if size > MaxBatchMeteredBytes {
		return 0, newValidationError(fmt.Sprintf("batch size %d bytes exceeds maximum %d bytes (1 MiB)", size, MaxBatchMeteredBytes))
	}
	return int64(size), nil
}

// isFenceCommand reports whether record is a fence command record.
func isFenceCommand(record AppendRecord) bool {
	return len(record.Headers) == 1 && len(record.Headers[0].Name) == 0 && string(record.Headers[0].Value) == "fence"
}

func prepareAppendInput(input *AppendInput) (*AppendInput, int64, error) {
	// Checked before copying, so an oversized batch is rejected without being
	// copied, then re-validated on the immutable snapshot (spec C10).
	if _, err := validateAppendInput(input); err != nil {
		return nil, 0, err
	}
	cloned := cloneAppendInput(input)
	size, err := validateAppendInput(cloned)
	if err != nil {
		return nil, 0, err
	}
	return cloned, size, nil
}

func cloneAppendInput(input *AppendInput) *AppendInput {
	if input == nil {
		return nil
	}
	return &AppendInput{
		Records:      cloneAppendRecords(input.Records),
		MatchSeqNum:  cloneUint64Ptr(input.MatchSeqNum),
		FencingToken: cloneStringPtr(input.FencingToken),
	}
}

func cloneAppendRecords(records []AppendRecord) []AppendRecord {
	cloned := make([]AppendRecord, len(records))
	for i, record := range records {
		cloned[i] = cloneAppendRecord(record)
	}
	return cloned
}

func cloneAppendRecord(record AppendRecord) AppendRecord {
	var cloned AppendRecord
	if len(record.Headers) > 0 {
		cloned.Headers = make([]Header, len(record.Headers))
		for j, h := range record.Headers {
			cloned.Headers[j] = Header{
				Name:  append([]byte(nil), h.Name...),
				Value: append([]byte(nil), h.Value...),
			}
		}
	}

	if record.Timestamp != nil {
		ts := *record.Timestamp
		cloned.Timestamp = &ts
	}

	if len(record.Body) > 0 {
		buf := make([]byte, len(record.Body))
		copy(buf, record.Body)
		cloned.Body = buf
	}
	return cloned
}

func cloneUint64Ptr(src *uint64) *uint64 {
	if src == nil {
		return nil
	}
	val := *src
	return &val
}

func cloneStringPtr(src *string) *string {
	if src == nil {
		return nil
	}
	val := *src
	return &val
}

func cloneEncryptionKeyPtr(src *EncryptionKey) *EncryptionKey {
	if src == nil {
		return nil
	}

	val := *src
	return &val
}

func cloneStreamConfigPtr(src *StreamConfig) *StreamConfig {
	if src == nil {
		return nil
	}

	clone := *src
	if src.DeleteOnEmpty != nil {
		clone.DeleteOnEmpty = new(*src.DeleteOnEmpty)
		if src.DeleteOnEmpty.MinAgeSecs != nil {
			clone.DeleteOnEmpty.MinAgeSecs = new(*src.DeleteOnEmpty.MinAgeSecs)
		}
	}
	if src.RetentionPolicy != nil {
		clone.RetentionPolicy = new(*src.RetentionPolicy)
		if src.RetentionPolicy.Age != nil {
			clone.RetentionPolicy.Age = new(*src.RetentionPolicy.Age)
		}
		if src.RetentionPolicy.Infinite != nil {
			clone.RetentionPolicy.Infinite = new(*src.RetentionPolicy.Infinite)
		}
	}
	if src.StorageClass != nil {
		clone.StorageClass = new(*src.StorageClass)
	}
	if src.Timestamping != nil {
		clone.Timestamping = new(*src.Timestamping)
		if src.Timestamping.Mode != nil {
			clone.Timestamping.Mode = new(*src.Timestamping.Mode)
		}
		if src.Timestamping.Uncapped != nil {
			clone.Timestamping.Uncapped = new(*src.Timestamping.Uncapped)
		}
	}

	return &clone
}

func cloneReadSessionOptions(opts *ReadOptions) *ReadOptions {
	if opts == nil {
		return nil
	}

	clone := *opts

	if opts.Count != nil {
		val := *opts.Count
		clone.Count = &val
	}
	if opts.Bytes != nil {
		val := *opts.Bytes
		clone.Bytes = &val
	}
	if opts.Wait != nil {
		val := *opts.Wait
		clone.Wait = &val
	}
	if opts.Until != nil {
		val := *opts.Until
		clone.Until = &val
	}
	if opts.Clamp != nil {
		val := *opts.Clamp
		clone.Clamp = &val
	}
	return &clone
}

func isRetryableReadError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var classified S2Error
	return errors.As(err, &classified) && classified.IsRetryable()
}

func shouldRetryError(err error, config *RetryConfig) bool {
	var classified S2Error
	if !errors.As(err, &classified) || !classified.IsRetryable() {
		return false
	}

	if config.AppendRetryPolicy.isNoSideEffects() {
		return classified.HasNoSideEffects()
	}

	return true
}
