package faulttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/s2"
	"google.golang.org/protobuf/proto"
)

type batch struct {
	Records []s2.AppendRecord `json:"records"`
	Fault   string            `json:"fault,omitempty"`
	Match   bool              `json:"match,omitempty"`
}

// trace is a replayable workload and fault plan: batches appended in order,
// each through its own proxy listener, then a unary read, a tail check, and a
// streaming read with ReadFaults.
type trace struct {
	Session     bool                 `json:"session"`
	Policy      s2.AppendRetryPolicy `json:"policy"`
	Compression s2.CompressionType   `json:"compression,omitempty"`
	Fragment    int                  `json:"fragment,omitempty"`
	Batches     []batch              `json:"batches"`
	ReadFaults  []readFault          `json:"read_faults,omitempty"`
	Count       uint64               `json:"count,omitempty"`
	Bytes       uint64               `json:"bytes,omitempty"`
}

type harness struct {
	t           *testing.T
	script      trace
	proxy       *faultProxy
	basin, name string
	dir         string
}

func newHarness(t *testing.T, endpoint string, script trace) *harness {
	t.Helper()
	basin, name := provision(t, endpoint)
	plans := make([]faultPlan, len(script.Batches)+2)
	for i, b := range script.Batches {
		plans[i].Fault = b.Fault
	}
	plans[len(script.Batches)+1].Reads = script.ReadFaults
	p := newFaultProxy(t, endpoint, plans)
	p.fragment = script.Fragment
	p.compression = script.Compression
	dir := resultDir(t)
	data, _ := json.MarshalIndent(script, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "trace.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		wire, _ := json.MarshalIndent(p.wire, "", "  ")
		_ = os.WriteFile(filepath.Join(dir, "wire.json"), wire, 0600)
	})
	return &harness{t: t, script: script, proxy: p, basin: basin, name: name, dir: dir}
}

func (h *harness) stream(id int) *s2.StreamClient {
	client := newClient(h.t, h.proxy.endpoint(id), h.script.Compression, h.script.Policy)
	return client.Basin(h.basin).Stream(s2.StreamName(h.name))
}

// spec: r1 T2c, E5
func TestReplay(t *testing.T) {
	lite := newLite(t)
	if path := os.Getenv("S2_FAULT_TRACE"); path != "" {
		var script trace
		if err := decodeStrict(path, &script); err != nil {
			t.Fatal(err)
		}
		checkReplay(t, lite.endpoint, script)
		return
	}
	for mode := byte(0); mode < 12; mode++ {
		for fault := byte(0); fault < 6; fault++ {
			t.Run(fmt.Sprintf("%d/%d", mode, fault), func(t *testing.T) {
				checkReplay(t, lite.endpoint, makeTrace([]byte{mode | fault/2<<4 | fault%2<<6, fault, 3, 1, 255, 192}))
			})
		}
	}
}

// The checks must reject a wrong ACK or wrong records.
func TestReplayRejectsCorruption(t *testing.T) {
	lite := newLite(t)
	for _, target := range []string{"ack", "records"} {
		t.Run(target, func(t *testing.T) {
			h := newHarness(t, lite.endpoint, makeTrace([]byte{0, 0}))
			h.proxy.mu.Lock()
			h.proxy.corrupt = func(message proto.Message) {
				switch m := message.(type) {
				case *pb.AppendAck:
					if target == "ack" {
						m.End.SeqNum++
					}
				case *pb.ReadBatch:
					if target == "records" && len(m.Records) > 0 {
						m.Records[0].Body = []byte("corrupt")
					}
				}
			}
			h.proxy.mu.Unlock()
			if err := h.replay(); err == nil || !strings.Contains(err.Error(), target) {
				t.Fatalf("expected %s violation, got %v", target, err)
			}
		})
	}
}

func TestReplayDeterministic(t *testing.T) {
	lite := newLite(t)
	var history []string
	for range 2 {
		h := newHarness(t, lite.endpoint, makeTrace([]byte{9, 4, 2, 5}))
		if err := h.replay(); err != nil {
			t.Fatal(err)
		}
		h.proxy.mu.Lock()
		got := slices.Clone(h.proxy.wire)
		h.proxy.mu.Unlock()
		if history != nil && !slices.Equal(history, got) {
			t.Fatalf("replay changed history: %v != %v", history, got)
		}
		history = got
	}
}

func FuzzReplay(f *testing.F) {
	endpoint := fuzzLite(f)
	f.Add([]byte{0, 0, 3, 1})
	f.Add([]byte{5, 2, 1, 4})
	f.Add([]byte{9, 4, 2, 5})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 2 || len(data) > 32 {
			return
		}
		checkReplay(t, endpoint, makeTrace(data))
	})
}

// makeTrace derives a trace from fuzz bytes: data[0] picks session or unary
// appends, the retry policy, compression, fragmentation and read limits;
// data[1] the first batch's fault and the read faults; each later byte a
// batch.
func makeTrace(data []byte) trace {
	script := trace{
		Session: data[0]&1 != 0, Policy: s2.AppendRetryPolicyAll,
		Compression: s2.CompressionType(data[0] / 4 % 3),
		Fragment:    []int{0, 1, 7, 1024}[data[0]/4%4],
		ReadFaults:  []readFault{{After: int(data[1] % 3), Kind: readReset}, {After: 1, Kind: []string{readUnavailable, readTruncate}[data[0]>>6&1]}},
	}
	if data[0]&2 != 0 {
		script.Policy = s2.AppendRetryPolicyNoSideEffects
	}
	for i, value := range data[1:] {
		b := batch{Match: value&1 != 0}
		if i == 0 {
			b.Fault = []string{"", beforeCommit, afterCommit}[value/2%3]
		}
		for j := 0; j <= int(value)%3; j++ {
			b.Records = append(b.Records, s2.AppendRecord{
				Body:    bytes.Repeat([]byte{byte(i), byte(j), value}, 1+int(value)*2),
				Headers: []s2.Header{{Name: []byte("id"), Value: []byte{byte(i), byte(j)}}},
			})
		}
		script.Batches = append(script.Batches, b)
	}
	if data[0]&16 != 0 {
		script.Count = uint64(data[1]%8 + 1)
	}
	if data[0]&32 != 0 {
		script.Bytes = (uint64(data[1]) + 1) * 32
	}
	return script
}

func checkReplay(t *testing.T, endpoint string, script trace) {
	t.Helper()
	if err := script.validate(); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, endpoint, script)
	if err := h.replay(); err != nil {
		h.proxy.mu.Lock()
		defer h.proxy.mu.Unlock()
		t.Fatalf("%v; artifacts: %s; history: %v", err, h.dir, h.proxy.wire)
	}
}

// decodeStrict decodes exactly one JSON value with no unknown fields.
func decodeStrict(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: trailing data after the trace", path)
	}
	return nil
}

func (s trace) validate() error {
	if s.Policy != s2.AppendRetryPolicyAll && s.Policy != s2.AppendRetryPolicyNoSideEffects {
		return fmt.Errorf("invalid retry policy %q", s.Policy)
	}
	if len(s.Batches) == 0 || len(s.Batches) > 32 || len(s.ReadFaults) > 2 || s.Fragment < 0 || s.Compression > s2.CompressionGzip {
		return errors.New("invalid trace bounds")
	}
	var count int
	var size uint64
	for _, b := range s.Batches {
		count += len(b.Records)
		if len(b.Records) == 0 || len(b.Records) > 32 {
			return errors.New("batch must contain 1–32 records")
		}
		if b.Fault != "" && b.Fault != beforeCommit && b.Fault != afterCommit {
			return fmt.Errorf("unknown append fault %q", b.Fault)
		}
		for _, r := range b.Records {
			size += recordBytes(s2.SequencedRecord{Body: r.Body, Headers: r.Headers})
			if r.Timestamp != nil || len(r.Body) > 4096 {
				return errors.New("records must omit timestamps and have bodies at most 4096 bytes")
			}
			for _, header := range r.Headers {
				if len(header.Name) == 0 {
					return errors.New("command records are not supported")
				}
			}
		}
	}
	if count > 128 || size > 256*1024 {
		return errors.New("trace exceeds 128 records or 256 KiB")
	}
	for _, fault := range s.ReadFaults {
		if fault.After < 0 || (fault.Kind != readReset && fault.Kind != readUnavailable && fault.Kind != readTruncate) {
			return fmt.Errorf("invalid read fault %+v", fault)
		}
	}
	return nil
}

// replay appends each batch and checks its outcome, retries and ACK against a
// model of the stream, then checks the stream with a unary read, a tail check
// and a faulted streaming read.
func (h *harness) replay() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var expected []s2.SequencedRecord
	for i, b := range h.script.Batches {
		input := &s2.AppendInput{Records: slices.Clone(b.Records)}
		for j := range input.Records {
			input.Records[j].Timestamp = new(uint64(42))
		}
		start := uint64(len(expected))
		if b.Match {
			input.MatchSeqNum = &start
		}
		// A lost ACK is retried only under AppendRetryPolicyAll. The retry
		// appends a second copy, unless MatchSeqNum rejects it.
		wantError := b.Fault == afterCommit && (b.Match || h.script.Policy == s2.AppendRetryPolicyNoSideEffects)
		attempts, copies := 1, 1
		if b.Fault == beforeCommit || (b.Fault == afterCommit && h.script.Policy == s2.AppendRetryPolicyAll) {
			attempts = 2
		}
		if b.Fault == afterCommit && !wantError {
			copies = 2
		}
		for range copies {
			for _, r := range b.Records {
				expected = append(expected, s2.SequencedRecord{SeqNum: uint64(len(expected)), Timestamp: 42, Body: r.Body, Headers: r.Headers})
			}
		}
		ack, lastAck, err := appendBatch(ctx, h.stream(i), h.script.Session, input)
		if ctx.Err() != nil || (err != nil) != wantError {
			return fmt.Errorf("batch %d: expected error=%t, got %v", i, wantError, err)
		}
		if wantError {
			if err := checkLostAck(err, h.script.Policy); err != nil {
				return fmt.Errorf("batch %d: %w", i, err)
			}
		}
		if got := h.proxy.attemptsFor(i); got != attempts {
			return fmt.Errorf("batch %d: attempts=%d, want %d", i, got, attempts)
		}
		if !wantError {
			end := uint64(len(expected))
			want := s2.AppendAck{
				Start: s2.StreamPosition{SeqNum: end - uint64(len(b.Records)), Timestamp: 42},
				End:   s2.StreamPosition{SeqNum: end, Timestamp: 42},
				Tail:  s2.StreamPosition{SeqNum: end, Timestamp: 42},
			}
			if ack == nil || *ack != want {
				return fmt.Errorf("batch %d: ack=%+v, want %+v", i, ack, want)
			}
			if h.script.Session && (lastAck == nil || *lastAck != want) {
				return fmt.Errorf("batch %d: session's last ack %+v differs from the batch ack", i, lastAck)
			}
		}
	}
	reader := h.stream(len(h.script.Batches))
	got, err := reader.Read(ctx, &s2.ReadOptions{Start: s2.ReadFromSeqNum(0)})
	if err != nil {
		return err
	}
	if !sameRecords(got.Records, expected) {
		return errors.New("committed records differ from model")
	}
	tail, err := reader.CheckTail(ctx)
	if err != nil || tail.SeqNum != uint64(len(expected)) {
		return fmt.Errorf("tail=%+v, err=%v, want %d", tail, err, len(expected))
	}
	count := uint64(len(expected))
	if h.script.Count > 0 && h.script.Count < count {
		count = h.script.Count
	}
	opts := &s2.ReadOptions{Start: s2.ReadFromSeqNum(0), Count: &count}
	expected = expected[:count]
	if h.script.Bytes > 0 {
		opts.Bytes = &h.script.Bytes
		var used uint64
		for i, record := range expected {
			used += recordBytes(record)
			if used > h.script.Bytes {
				expected = expected[:i]
				break
			}
		}
	}
	id := len(h.script.Batches) + 1
	session, err := h.stream(id).ReadSession(ctx, opts)
	if err != nil {
		return err
	}
	defer session.Close()
	var records []s2.SequencedRecord
	for session.Next() {
		records = append(records, session.Record())
		select {
		case h.proxy.readSeen[id] <- struct{}{}:
		default:
		}
	}
	if session.Err() != nil || !sameRecords(records, expected) || ctx.Err() != nil {
		return fmt.Errorf("streaming read: got %d records, want %d; err=%v; context=%v", len(records), len(expected), session.Err(), ctx.Err())
	}
	// Each read fault costs at most one more attempt: none if it lands after
	// the last record. A fault planned past the last record never fires.
	if attempts, fired := h.proxy.attemptsFor(id), h.proxy.firedFor(id); attempts < fired || attempts > fired+1 {
		return fmt.Errorf("streaming read: %d attempts after %d faults", attempts, fired)
	}
	return nil
}

// checkLostAck checks the error from an append whose first attempt committed
// but lost its ACK. Whatever ends the append, the SDK must not report it as
// having had no side effects (spec E5).
func checkLostAck(err error, policy s2.AppendRetryPolicy) error {
	var s2Err s2.S2Error
	if !errors.As(err, &s2Err) || s2Err.HasNoSideEffects() {
		return fmt.Errorf("append that took effect reported no side effects: %v", err)
	}
	if policy == s2.AppendRetryPolicyAll {
		// The retry was rejected by MatchSeqNum.
		var indefinite *s2.IndefiniteAppendError
		var mismatch *s2.SeqNumMismatchError
		if !errors.As(err, &indefinite) || !errors.As(indefinite.FinalAttemptError(), &mismatch) {
			return fmt.Errorf("expected an IndefiniteAppendError after a sequence mismatch, got %v", err)
		}
		return nil
	}
	var server *s2.ServerError
	if !errors.As(err, &server) || server.Code != "unavailable" {
		return fmt.Errorf("expected the unretried unavailable error, got %v", err)
	}
	return nil
}

// appendBatch appends input with a unary append, or on a new append session,
// returning the session's last ack too.
func appendBatch(ctx context.Context, stream *s2.StreamClient, useSession bool, input *s2.AppendInput) (*s2.AppendAck, *s2.AppendAck, error) {
	if !useSession {
		ack, err := stream.Append(ctx, input)
		return ack, nil, err
	}
	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer session.Close()
	ticket, err := session.Submit(ctx, input)
	if err != nil {
		return nil, nil, err
	}
	ack, err := ticket.Ack(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := session.Close(); err != nil {
		return nil, nil, err
	}
	return ack, session.State().LastAck, nil
}

func sameRecords(a, b []s2.SequencedRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i, r := range a {
		want := b[i]
		if r.SeqNum != want.SeqNum || r.Timestamp != want.Timestamp || !bytes.Equal(r.Body, want.Body) || len(r.Headers) != len(want.Headers) {
			return false
		}
		for j, header := range r.Headers {
			if !bytes.Equal(header.Name, want.Headers[j].Name) || !bytes.Equal(header.Value, want.Headers[j].Value) {
				return false
			}
		}
	}
	return true
}

// recordBytes is a record's metered size.
func recordBytes(r s2.SequencedRecord) uint64 {
	n := 8 + len(r.Body) + 2*len(r.Headers)
	for _, header := range r.Headers {
		n += len(header.Name) + len(header.Value)
	}
	return uint64(n)
}
