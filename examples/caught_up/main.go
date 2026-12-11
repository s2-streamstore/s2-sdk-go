package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	basinName := s2.BasinName(fmt.Sprintf("caught-up-%d", time.Now().UnixMilli()))
	streamName := s2.StreamName("example")
	if _, err := client.Basins.Create(ctx, s2.CreateBasinArgs{Basin: basinName}); err != nil {
		log.Fatal(err)
	}
	basin := client.Basin(string(basinName))
	if _, err := basin.Streams.Create(ctx, s2.CreateStreamArgs{Stream: streamName}); err != nil {
		log.Fatal(err)
	}
	stream := basin.Stream(streamName)

	if _, err := stream.Append(ctx, &s2.AppendInput{Records: []s2.AppendRecord{
		{Body: []byte("first")},
		{Body: []byte("second")},
	}}); err != nil {
		log.Fatal(err)
	}

	session, err := stream.ReadSession(ctx, &s2.ReadOptions{Start: s2.ReadFromTailOffset(2)})
	if err != nil {
		log.Fatal(err)
	}

	for record, err := range session.UntilCaughtUp() {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("Read before catching up:", record.SeqNum)
	}
	if tail := session.LastObservedTail(); tail != nil {
		fmt.Println("Caught up; next sequence number is", tail.SeqNum)
	}

	ack, err := stream.Append(ctx, &s2.AppendInput{Records: []s2.AppendRecord{{Body: []byte("third")}}})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Appended another record at sequence number", ack.Start.SeqNum)

	for session.Next() {
		record := session.Record()
		fmt.Println("Read after catching up:", record.SeqNum)
		if record.SeqNum == ack.Start.SeqNum {
			break
		}
	}
	if err := session.Err(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Session is caught up again:", session.IsCaughtUp())

	session.Close()
	if err := basin.Streams.Delete(ctx, streamName); err != nil {
		log.Fatal(err)
	}
	if err := client.Basins.Delete(ctx, basinName); err != nil {
		log.Fatal(err)
	}
}
