package s2

import (
	"context"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// Opening an append session or a Producer starts no goroutine, so one that
// is never used leaves nothing running.
//
// spec: r1 A3
func TestOpeningAppendSessionStartsNoGoroutine(t *testing.T) {
	stream := newScriptedStreamClient(&scriptedAppendServer{t: t})
	ctx := context.Background()
	before := runtime.NumGoroutine()
	for range 10 {
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		producer, err := stream.Producer(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer producer.Close()
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("opening 10 sessions and 10 producers started %d goroutines", after-before)
	}
}

// An append request with nothing pending for 90 s is closed, and the next
// batch opens a new one.
//
// spec: r1 A3
func TestAppendSessionClosesIdleRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &scriptedAppendServer{t: t}
		stream := newScriptedStreamClient(server)
		ctx, cancel := context.WithCancel(context.Background())
		session, err := stream.AppendSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Canceled before Close, so a failed check never leaves Close waiting.
		defer session.Close()
		defer cancel()
		appendBatch := func(seqNum uint64) {
			t.Helper()
			ticket, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			server.ack(seqNum, false)
			if _, err := ticket.Ack(ctx); err != nil {
				t.Fatalf("ack %d: %v", seqNum, err)
			}
		}

		appendBatch(0)
		server.mu.Lock()
		first := server.contexts[0]
		server.mu.Unlock()

		time.Sleep(appendIdleTimeout - time.Second)
		synctest.Wait()
		if first.Err() != nil {
			t.Fatal("the request closed before it was idle for 90s")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if first.Err() == nil {
			t.Fatal("the request stayed open after being idle for 90s")
		}

		appendBatch(1)
		if got := len(server.requests()); got != 2 {
			t.Fatalf("sent %d requests, want 2", got)
		}
	})
}
