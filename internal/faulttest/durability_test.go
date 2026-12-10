package faulttest

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

// TestLiteDurability kills Lite after it commits an append from a unary
// append, an append session or a Producer, but before the SDK sees the ACK,
// then restarts it on the same storage. The history must hold, and acked
// records and the fencing token must survive a second restart.
//
// spec: r1 E3, E5
func TestLiteDurability(t *testing.T) {
	checker := checkerBinary(t)
	if path := os.Getenv("S2_DURABILITY_TRACE"); path != "" {
		var script concurrentTrace
		if err := decodeStrict(path, &script); err != nil {
			t.Fatal(err)
		}
		checkLiteDurability(t, checker, script)
		return
	}
	for writer, kind := range []string{opAppend, opSession, opProducer} {
		t.Run(kind, func(t *testing.T) {
			script := concurrentScenario(byte(writer))
			for i := range 3 {
				script.Waves[4][i].Fault = ""
			}
			script.Waves[4][writer].Fault = crashAfterCommit
			script.Waves[4][(writer+1)%3].Fault = beforeCommit
			checkLiteDurability(t, checker, script)
		})
	}
}

func checkLiteDurability(t *testing.T, checker string, script concurrentTrace) {
	t.Helper()
	lite := newLite(t)
	basin, name := provision(t, lite.endpoint)
	var once sync.Once
	var crashErr error
	runConcurrent(t, checker, lite.endpoint, basin, name, script, func() error {
		once.Do(func() { crashErr = lite.kill() })
		return crashErr
	}, lite.start)
	if lite.generation != 2 {
		t.Fatalf("expected one crash and restart, got %d Lite starts", lite.generation)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stream := testClient(t, lite.endpoint, s2.CompressionNone).Basin(basin).Stream(s2.StreamName(name))
	before, err := readPrefix(ctx, stream, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := lite.kill(); err != nil {
		t.Fatal(err)
	}
	if err := lite.start(); err != nil {
		t.Fatal(err)
	}
	after, err := readPrefix(ctx, stream, nil)
	if err != nil || !sameRecords(before, after) {
		t.Fatalf("durable records changed after SIGKILL: before=%d after=%d err=%v", len(before), len(after), err)
	}
	input := &s2.AppendInput{
		Records:      []s2.AppendRecord{{Body: []byte("after-restart")}},
		MatchSeqNum:  new(uint64(len(after))),
		FencingToken: new("stale-after-restart"),
	}
	_, err = stream.Append(ctx, input)
	var mismatch *s2.FencingTokenMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("stale fencing token accepted after restart: %v", err)
	}
	for _, record := range after {
		if record.IsCommandRecord() && string(record.Headers[0].Value) == fenceCommand {
			input.FencingToken = new(string(record.Body))
		}
	}
	ack, err := stream.Append(ctx, input)
	if err != nil || ack.Start.SeqNum != uint64(len(after)) {
		t.Fatalf("append at recovered tail: ack=%+v err=%v", ack, err)
	}
}

// TestConcurrentEndpoint runs a concurrent trace through the proxy against an
// existing endpoint, such as S2, with S2_FAULT_ACCESS_TOKEN. It creates and
// deletes its own basin.
func TestConcurrentEndpoint(t *testing.T) {
	endpoint := os.Getenv("S2_FAULT_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S2_FAULT_ENDPOINT to test an existing S2 endpoint")
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	checker := checkerBinary(t)
	basin, name := provision(t, endpoint)
	runConcurrent(t, checker, endpoint, basin, name, concurrentScenario(0), nil, nil)
}
