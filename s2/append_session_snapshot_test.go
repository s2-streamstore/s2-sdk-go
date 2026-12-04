package s2

import (
	"context"
	"testing"
	"testing/synctest"
)

// A batch or record is copied when Submit is called, so changing it while
// Submit waits for capacity has no effect on what is accepted.
//
// spec: r1 C10
func TestSubmitCopiesInputBeforeWaitingForCapacity(t *testing.T) {
	// A record whose metered size is exactly 1 MiB.
	fullRecord := func() AppendRecord { return AppendRecord{Body: make([]byte, minInflightBytes-8)} }
	open := func(t *testing.T) (*StreamClient, *transportAppendSession) {
		stream := newTestStreamClientForAppend(DefaultRetryConfig)
		transport := newTransportSession(stream, &signalWriteCloser{})
		transport.acksCh = make(chan *AppendAck, 2)
		stream.appendSessionFactory = func(context.Context) (*transportAppendSession, error) {
			return transport, nil
		}
		return stream, transport
	}
	firstAck := &AppendAck{End: StreamPosition{SeqNum: 1}, Tail: StreamPosition{SeqNum: 1}}

	t.Run("append session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stream, transport := open(t)
			ctx, cancel := context.WithCancel(context.Background())
			session, err := stream.AppendSession(ctx, &AppendSessionOptions{MaxUnackedBytes: minInflightBytes})
			if err != nil {
				t.Fatal(err)
			}
			// Canceled before Close, so a failed check never leaves Close waiting.
			defer session.Close()
			defer cancel()
			if _, err := session.Submit(ctx, &AppendInput{Records: []AppendRecord{fullRecord()}}); err != nil {
				t.Fatal(err)
			}

			body := []byte("before")
			input := &AppendInput{Records: []AppendRecord{{Body: body}}}
			submitted := make(chan error, 1)
			go func() {
				_, err := session.Submit(ctx, input)
				submitted <- err
			}()
			// Submit now waits for capacity.
			synctest.Wait()
			copy(body, "AFTER!")
			input.Records = append(input.Records, fullRecord())
			transport.acksCh <- firstAck
			if err := <-submitted; err != nil {
				t.Fatal(err)
			}

			session.inflightMu.RLock()
			accepted := session.lastEntry.input.Records
			session.inflightMu.RUnlock()
			if len(accepted) != 1 || string(accepted[0].Body) != "before" {
				t.Fatalf("accepted %d records, the first with body %q; want the 1 record %q that was submitted",
					len(accepted), accepted[0].Body, "before")
			}
		})
	})

	t.Run("producer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stream, transport := open(t)
			ctx, cancel := context.WithCancel(context.Background())
			producer, err := stream.Producer(ctx, &ProducerOptions{MaxUnackedBytes: 2 * minInflightBytes})
			if err != nil {
				t.Fatal(err)
			}
			defer producer.Close()
			defer cancel()
			// Two full records use all the capacity.
			for range 2 {
				if _, err := producer.Submit(ctx, fullRecord()); err != nil {
					t.Fatal(err)
				}
			}

			body := []byte("before")
			submitted := make(chan error, 1)
			go func() {
				_, err := producer.Submit(ctx, AppendRecord{Body: body})
				submitted <- err
			}()
			synctest.Wait()
			copy(body, "AFTER!")
			transport.acksCh <- firstAck
			if err := <-submitted; err != nil {
				t.Fatal(err)
			}

			producer.mu.Lock()
			accepted := producer.partial.records
			producer.mu.Unlock()
			if len(accepted) != 1 || string(accepted[0].Body) != "before" {
				t.Fatalf("accepted %q, want the record %q that was submitted", accepted[0].Body, "before")
			}
		})
	})
}
