// Documentation examples for Streams page.
//
// Run with: go run ./examples/docs_streams
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx := context.Background()
	basinName := os.Getenv("S2_BASIN")
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin(basinName)

	// Create a temporary stream for examples
	streamName := fmt.Sprintf("docs-streams-%d", time.Now().UnixMilli())
	basin.Streams.Create(ctx, s2.CreateStreamArgs{Stream: s2.StreamName(streamName)})

	stream := basin.Stream(s2.StreamName(streamName))

	{
		// ANCHOR: simple-append
		ack, _ := stream.Append(ctx, &s2.AppendInput{
			Records: []s2.AppendRecord{
				{Body: []byte("first event")},
				{Body: []byte("second event")},
			},
		})

		// ack tells us where the records landed
		fmt.Printf("Wrote records %d through %d\n", ack.Start.SeqNum, ack.End.SeqNum-1)
		// ANCHOR_END: simple-append
	}

	{
		// ANCHOR: simple-read
		batch, _ := stream.Read(ctx, &s2.ReadOptions{
			Start: s2.ReadFromSeqNum(0),
			Count: new(uint64(100)),
		})

		for _, record := range batch.Records {
			fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
		}
		// ANCHOR_END: simple-read
	}

	{
		// ANCHOR: append-session
		session, _ := stream.AppendSession(ctx, nil)

		// Submit waits for capacity (this is where backpressure happens),
		// accepts the batch, and returns a ticket.
		ticket, _ := session.Submit(ctx, &s2.AppendInput{
			Records: []s2.AppendRecord{
				{Body: []byte("event-1")},
				{Body: []byte("event-2")},
			},
		})

		// Wait for durability
		ack, _ := ticket.Ack(ctx)
		fmt.Printf("Durable at seqNum %d\n", ack.Start.SeqNum)

		session.Close()
		// ANCHOR_END: append-session
	}

	{
		// ANCHOR: producer
		producer, _ := stream.Producer(ctx, &s2.ProducerOptions{
			Linger: new(5 * time.Millisecond),
		})

		// Submit individual records
		ticket, _ := producer.Submit(ctx, s2.AppendRecord{Body: []byte("my event")})

		// Send the partial batch and wait for durability without closing the producer
		producer.Flush(ctx)

		// Get the exact sequence number
		ack, _ := ticket.Ack(ctx)
		fmt.Printf("Record durable at seqNum %d\n", ack.SeqNum)

		producer.Close()
		// ANCHOR_END: producer
	}

	{
		// ANCHOR: check-tail
		tail, _ := stream.CheckTail(ctx)
		fmt.Printf("Stream has %d records\n", tail.SeqNum)
		// ANCHOR_END: check-tail
	}

	fmt.Println("Streams examples completed")

	// The following read session examples are for documentation snippets only.
	// They are not executed unless RUN_READ_SESSIONS is set because they would
	// block waiting for new records.
	if os.Getenv("RUN_READ_SESSIONS") == "" {
		basin.Streams.Delete(ctx, s2.StreamName(streamName))
		return
	}

	// ANCHOR: read-session
	readSession, _ := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0),
	})
	defer readSession.Close()

	for readSession.Next() {
		record := readSession.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
	}
	if err := readSession.Err(); err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: read-session

	// ANCHOR: read-session-tail-offset
	// Start reading from 10 records before the current tail
	tailOffsetSession, _ := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromTailOffset(10),
	})
	defer tailOffsetSession.Close()

	for tailOffsetSession.Next() {
		record := tailOffsetSession.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
	}
	if err := tailOffsetSession.Err(); err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: read-session-tail-offset

	// ANCHOR: read-session-timestamp
	// Start reading from a specific timestamp
	oneHourAgo := uint64(time.Now().Add(-time.Hour).UnixMilli())
	timestampSession, _ := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromTimestamp(oneHourAgo),
	})
	defer timestampSession.Close()

	for timestampSession.Next() {
		record := timestampSession.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
	}
	if err := timestampSession.Err(); err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: read-session-timestamp

	// ANCHOR: read-session-until
	// Read records until a specific timestamp
	oneHourAgo = uint64(time.Now().Add(-time.Hour).UnixMilli())
	untilSession, _ := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0),
		Until: &oneHourAgo,
	})
	defer untilSession.Close()

	for untilSession.Next() {
		record := untilSession.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
	}
	if err := untilSession.Err(); err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: read-session-until

	// ANCHOR: read-session-wait
	// Read all available records, and once reaching the current tail, wait an additional 30 seconds for new ones
	waitSession, _ := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0),
		Wait:  new(uint32(30)),
	})
	defer waitSession.Close()

	for waitSession.Next() {
		record := waitSession.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, string(record.Body))
	}
	if err := waitSession.Err(); err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: read-session-wait

	basin.Streams.Delete(ctx, s2.StreamName(streamName))
}
