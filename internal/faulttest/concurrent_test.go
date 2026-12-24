package faulttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

const (
	opAppend     = "append"
	opSession    = "session"
	opProducer   = "producer"
	opRead       = "read"
	opTail       = "tail"
	fenceCommand = "fence"
)

type operation struct {
	Kind  string          `json:"kind"`
	Input *s2.AppendInput `json:"input,omitempty"`
	Fault string          `json:"fault,omitempty"`
}

// concurrentTrace runs each wave's operations at once, one wave after
// another, on one stream.
type concurrentTrace struct {
	Waves       [][]operation      `json:"waves"`
	Compression s2.CompressionType `json:"compression,omitempty"`
	// OneWinner lists the waves in which exactly one append must succeed.
	OneWinner []int `json:"one_winner,omitempty"`
}

// concurrentScenario races a unary append, an append session and a Producer
// in every wave, with a read and a tail check: plain appends, then
// MatchSeqNum, setting fencing tokens, fenced appends, faults before and
// after commit, and a read reset.
func concurrentScenario(seed byte) concurrentTrace {
	script := concurrentTrace{Compression: s2.CompressionType(seed % 3), OneWinner: []int{1, 2, 3}}
	for wave := range 6 {
		ops := make([]operation, 0, 5)
		for writer := range 3 {
			body := bytes.Repeat([]byte(fmt.Sprintf("seed=%d/wave=%d/writer=%d", seed, wave, writer)), 64)
			input := &s2.AppendInput{Records: []s2.AppendRecord{{Body: body, Headers: []s2.Header{{Name: []byte("writer"), Value: []byte{byte(writer)}}}}}}
			switch wave {
			case 1:
				input.MatchSeqNum = new(uint64(3))
			case 2:
				input.Records = []s2.AppendRecord{fenceRecord(fmt.Sprintf("fence-%d", writer))}
				input.MatchSeqNum = new(uint64(4))
			case 3:
				input.FencingToken = new(fmt.Sprintf("fence-%d", writer))
			}
			fault := ""
			if wave == 4 {
				fault = []string{afterCommit, beforeCommit, ""}[writer]
			}
			ops = append(ops, operation{Kind: []string{opAppend, opSession, opProducer}[writer], Input: input, Fault: fault})
		}
		ops = append(ops, operation{Kind: opRead}, operation{Kind: opTail})
		if wave == 5 {
			ops[3].Fault = readReset
		}
		script.Waves = append(script.Waves, ops)
	}
	return script
}

func fenceRecord(token string) s2.AppendRecord {
	record, err := s2.NewFenceCommandRecord(token, nil)
	if err != nil {
		panic(err)
	}
	return record
}

func (s concurrentTrace) validate() error {
	if len(s.Waves) == 0 || len(s.Waves) > 32 || s.Compression > s2.CompressionGzip {
		return errors.New("invalid concurrent trace bounds")
	}
	for _, wave := range s.Waves {
		if len(wave) == 0 || len(wave) > 8 {
			return errors.New("waves must contain 1–8 operations")
		}
		for _, op := range wave {
			switch op.Kind {
			case opAppend, opSession, opProducer:
				if op.Input == nil || len(op.Input.Records) != 1 {
					return errors.New("concurrent append operations require one record")
				}
				if op.Fault != "" && op.Fault != beforeCommit && op.Fault != afterCommit && op.Fault != crashAfterCommit {
					return fmt.Errorf("invalid append fault %q", op.Fault)
				}
			case opRead, opTail:
				if op.Input != nil || (op.Fault != "" && (op.Kind != opRead || op.Fault != readReset)) {
					return errors.New("invalid read/tail operation")
				}
			default:
				return fmt.Errorf("unknown operation %q", op.Kind)
			}
		}
	}
	return nil
}

// spec: r1 E3, E4, E5
func TestConcurrent(t *testing.T) {
	checker := checkerBinary(t)
	lite := newLite(t)
	if path := os.Getenv("S2_CONCURRENT_TRACE"); path != "" {
		var script concurrentTrace
		if err := decodeStrict(path, &script); err != nil {
			t.Fatal(err)
		}
		runConcurrentLite(t, checker, lite.endpoint, script)
		return
	}
	for seed := byte(0); seed < 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runConcurrentLite(t, checker, lite.endpoint, concurrentScenario(seed)) })
	}
}

func FuzzConcurrent(f *testing.F) {
	checker := checkerBinary(f)
	endpoint := fuzzLite(f)
	f.Add([]byte{0, 1, 2})
	f.Add([]byte{2, 3, 4, 5})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 || len(data) > 8 {
			return
		}
		script := concurrentScenario(data[0])
		script.Waves, script.OneWinner = script.Waves[:1], nil
		for i, value := range data {
			wave := []operation{{Kind: opRead}, {Kind: opTail}}
			for writer := range 2 {
				input := &s2.AppendInput{Records: []s2.AppendRecord{{Body: []byte{0, byte(i), byte(writer), value}}}}
				if i > 0 {
					if value&8 != 0 {
						input.MatchSeqNum = new(uint64(3 + 2*i))
					}
					if value&16 != 0 {
						input.Records = []s2.AppendRecord{fenceRecord(fmt.Sprintf("fuzz-%d", writer))}
					}
					if value&32 != 0 {
						input.FencingToken = new(fmt.Sprintf("fuzz-%d", writer))
					}
				}
				wave = append(wave, operation{Kind: []string{opAppend, opSession, opProducer}[int(value+byte(writer))%3], Input: input})
			}
			if i == 0 {
				wave[2].Fault = []string{"", beforeCommit, afterCommit}[value%3]
				wave[0].Fault = readReset
			}
			script.Waves = append(script.Waves, wave)
		}
		runConcurrentLite(t, checker, endpoint, script)
	})
}

func runConcurrentLite(t *testing.T, checker, endpoint string, script concurrentTrace) {
	t.Helper()
	basin, stream := provision(t, endpoint)
	runConcurrent(t, checker, endpoint, basin, stream, script, nil, nil)
}

// runConcurrent runs the waves through the proxy, then checks that the history
// is linearizable, that every acknowledged range holds its records, and that
// every planned fault fired. crash kills Lite for crashAfterCommit, and
// afterWave runs after each wave, such as to restart it.
func runConcurrent(t *testing.T, checker, endpoint, basin, streamName string, script concurrentTrace, crash, afterWave func() error) {
	t.Helper()
	if err := script.validate(); err != nil {
		t.Fatal(err)
	}
	dir := resultDir(t)
	data, err := json.MarshalIndent(script, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trace.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var plans []faultPlan
	for _, wave := range script.Waves {
		for _, op := range wave {
			plan := faultPlan{Input: op.Input, Fault: op.Fault}
			if op.Fault == readReset {
				plan = faultPlan{Reads: []readFault{{After: 1, Kind: readReset}}}
			}
			plans = append(plans, plan)
		}
	}
	p := newFaultProxy(t, endpoint, plans)
	p.crash = crash
	h := &history{}
	defer func() {
		_ = os.WriteFile(filepath.Join(dir, "history.jsonl"), h.jsonl(), 0600)
		p.mu.Lock()
		defer p.mu.Unlock()
		wire, _ := json.MarshalIndent(p.wire, "", "  ")
		_ = os.WriteFile(filepath.Join(dir, "wire.json"), wire, 0600)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var resultMu sync.Mutex
	var acknowledged []observedAppend
	var violations []error
	id := 0
	for waveID, wave := range script.Waves {
		ackedBefore := len(acknowledged)
		var wg sync.WaitGroup
		start := make(chan struct{})
		// Any operation may fail while Lite is down.
		crashing := false
		for _, op := range wave {
			if op.Fault == crashAfterCommit {
				if crash == nil {
					t.Fatal("crash_after_commit requires a managed Lite process")
				}
				crashing = true
			}
		}
		for _, op := range wave {
			opID := id
			id++
			var input any = "CheckTail"
			if op.Input != nil {
				input = appendStart(op.Input)
			} else if op.Kind == opRead {
				input = "Read"
			}
			client := testClient(t, p.endpoint(opID), script.Compression).Basin(basin).Stream(s2.StreamName(streamName))
			wg.Go(func() {
				<-start
				h.start(opID, input)
				var violation error
				switch op.Kind {
				case opAppend, opSession, opProducer:
					ack, err := performAppend(ctx, client, op)
					h.finish(opID, appendFinish(ack, err))
					violation = checkAppend(op, ack, err, crashing)
					if err == nil {
						resultMu.Lock()
						acknowledged = append(acknowledged, observedAppend{input: op.Input, start: ack.Start.SeqNum, end: ack.End.SeqNum, tail: ack.Tail.SeqNum})
						resultMu.Unlock()
					}
				case opRead:
					records, err := readPrefix(ctx, client, p.readSeen[opID])
					if err != nil {
						h.finish(opID, "ReadFailure")
						if !crashing {
							violation = fmt.Errorf("read failed: %w", err)
						}
					} else {
						h.finish(opID, readFinish(records, false))
						violation = contiguous(records)
					}
				case opTail:
					tail, err := client.CheckTail(ctx)
					if err != nil {
						h.finish(opID, "CheckTailFailure")
						if !crashing {
							violation = fmt.Errorf("tail failed: %w", err)
						}
					} else {
						h.finish(opID, map[string]any{"CheckTailSuccess": map[string]uint64{"tail": tail.SeqNum}})
					}
				}
				if violation != nil {
					resultMu.Lock()
					violations = append(violations, fmt.Errorf("op %d (%s): %w", opID, op.Kind, violation))
					resultMu.Unlock()
				}
			})
		}
		close(start)
		wg.Wait()
		if won := len(acknowledged) - ackedBefore; slices.Contains(script.OneWinner, waveID) && won != 1 {
			violations = append(violations, fmt.Errorf("wave %d: %d appends succeeded, want 1", waveID, won))
		}
		if afterWave != nil {
			if err := afterWave(); err != nil {
				t.Fatal(err)
			}
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
	}
	client := testClient(t, endpoint, script.Compression).Basin(basin).Stream(s2.StreamName(streamName))
	records, err := readPrefix(ctx, client, nil)
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	h.final(id, readFinish(records, true))
	if err := contiguous(records); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	acknowledged = append(acknowledged, p.committed...)
	p.mu.Unlock()
	for _, observed := range acknowledged {
		if observed.end != observed.start+uint64(len(observed.input.Records)) || observed.tail < observed.end || observed.tail > uint64(len(records)) {
			t.Fatalf("invalid or lost acknowledged range: [%d,%d), tail=%d, records=%d", observed.start, observed.end, observed.tail, len(records))
		}
		for i, input := range observed.input.Records {
			got := records[observed.start+uint64(i)]
			want := s2.SequencedRecord{SeqNum: got.SeqNum, Timestamp: got.Timestamp, Headers: input.Headers, Body: input.Body}
			if !sameRecords([]s2.SequencedRecord{got}, []s2.SequencedRecord{want}) {
				t.Fatalf("ack maps to different payload at %d", got.SeqNum)
			}
		}
	}
	if len(violations) > 0 {
		t.Fatal(errors.Join(violations...))
	}
	p.mu.Lock()
	for id, op := range p.ops {
		if (op.Fault != "" || len(op.Reads) > 0) && p.fired[id] == 0 {
			t.Errorf("op %d: planned fault was not injected", id)
		}
		// A lost ACK must not be retried under AppendRetryPolicyNoSideEffects,
		// and a rejected request must be retried once.
		want := map[string]int{afterCommit: 1, crashAfterCommit: 1, beforeCommit: 2}[op.Fault]
		if want > 0 && p.attempts[id] != want {
			t.Errorf("op %d (%s): %d attempts, want %d", id, op.Fault, p.attempts[id], want)
		}
	}
	p.mu.Unlock()
	if err := checkHistory(checker, dir, h.jsonl()); err != nil {
		t.Fatalf("%v; artifacts: %s", err, dir)
	}
}

// checkAppend checks one append's outcome on its own. The checker covers how
// the outcomes fit together.
func checkAppend(op operation, ack *s2.AppendAck, err error, crashing bool) error {
	if op.Fault == afterCommit || op.Fault == crashAfterCommit {
		if err == nil {
			return errors.New("append succeeded despite a lost ACK")
		}
		var s2Err s2.S2Error
		if !errors.As(err, &s2Err) || s2Err.HasNoSideEffects() {
			return fmt.Errorf("append that took effect reported no side effects: %w", err)
		}
		return nil
	}
	if err != nil {
		if crashing {
			return nil
		}
		var seqMismatch *s2.SeqNumMismatchError
		var fenceMismatch *s2.FencingTokenMismatchError
		// The checker accepts any definite failure, so check here that the
		// condition the append asked for really didn't hold.
		if want := op.Input.MatchSeqNum; want != nil && errors.As(err, &seqMismatch) && seqMismatch.AssignableSeqNum != *want {
			return nil
		}
		if want := op.Input.FencingToken; want != nil && errors.As(err, &fenceMismatch) && fenceMismatch.CurrentFencingToken != *want {
			return nil
		}
		return fmt.Errorf("unexpected append failure: %w", err)
	}
	if ack.End.SeqNum != ack.Start.SeqNum+uint64(len(op.Input.Records)) || ack.Tail.SeqNum < ack.End.SeqNum {
		return fmt.Errorf("invalid ack %+v", ack)
	}
	return nil
}

func performAppend(ctx context.Context, stream *s2.StreamClient, op operation) (*s2.AppendAck, error) {
	switch op.Kind {
	case opAppend:
		return stream.Append(ctx, op.Input)
	case opSession:
		ack, _, err := appendBatch(ctx, stream, true, op.Input)
		return ack, err
	}
	producer, err := stream.Producer(ctx, &s2.ProducerOptions{MaxBatchRecords: new(1), MatchSeqNum: op.Input.MatchSeqNum, FencingToken: op.Input.FencingToken})
	if err != nil {
		return nil, err
	}
	defer producer.Close()
	ticket, err := producer.Submit(ctx, op.Input.Records[0])
	if err != nil {
		return nil, err
	}
	ack, err := ticket.Ack(ctx)
	if err != nil {
		return nil, err
	}
	return &ack.Batch, nil
}

// readPrefix reads the whole stream from the head with a read session,
// signaling seen after each record.
func readPrefix(ctx context.Context, stream *s2.StreamClient, seen chan<- struct{}) ([]s2.SequencedRecord, error) {
	session, err := stream.ReadSession(ctx, &s2.ReadOptions{Start: s2.ReadFromSeqNum(0), Count: new(uint64(math.MaxUint64)), Wait: new(uint32(0))})
	if err != nil {
		return nil, err
	}
	defer session.Close()
	var records []s2.SequencedRecord
	for session.Next() {
		records = append(records, session.Record())
		select {
		case seen <- struct{}{}:
		default:
		}
	}
	if ctx.Err() != nil {
		return records, ctx.Err()
	}
	err = session.Err()
	// Reading an empty stream from the head is unwritten at tail 0.
	var unwritten *s2.ReadUnwrittenError
	if errors.As(err, &unwritten) && unwritten.Tail.SeqNum == uint64(len(records)) {
		err = nil
	}
	return records, err
}

func contiguous(records []s2.SequencedRecord) error {
	for i, record := range records {
		if record.SeqNum != uint64(i) {
			return fmt.Errorf("non-contiguous read: record %d has sequence %d", i, record.SeqNum)
		}
	}
	return nil
}
